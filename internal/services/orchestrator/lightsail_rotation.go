package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/checker"
	"microserver/internal/services/providers"
	"microserver/internal/services/settings"
)

const (
	lightsailPrepare         = "static_prepare"
	lightsailAllocate        = "static_allocate"
	lightsailSuspend         = "static_suspend"
	lightsailDetachOriginal  = "static_detach_original"
	lightsailAttachCandidate = "static_attach_candidate"
	lightsailVerify          = "static_verify"
	lightsailDetachCandidate = "static_detach_candidate"
	lightsailRestoreOriginal = "static_restore_original"
	lightsailReleaseFailed   = "static_release_failed"
	lightsailVerifyRollback  = "static_verify_rollback"
	lightsailPublishRollback = "static_publish_rollback"
	lightsailCleanup         = "static_cleanup"
	lightsailRetry           = "static_retry"
	lightsailFailureCooldown = 15 * time.Minute
)

type lightsailRotation struct {
	PreviousStatus string
	Original       providers.LightsailStaticIP
	ManagedBefore  providers.LightsailStaticIP
	Candidate      providers.LightsailStaticIP
	Request        *lightsailIPRequest
	Suspended      bool
	Retry          bool
	Failure        string
	RetryAfter     time.Time
}

func (o *Orchestrator) rotateLightsailIP(ctx context.Context, r *jobs.Run, s *models.Server, op *awsOperation) (jobErr error) {
	if s.ProviderAccount.Type != "aws_lightsail" {
		return errors.New("Static IP rotation requires a Lightsail account")
	}
	life, err := o.awsClient(s.ProviderAccount)
	if err != nil {
		return err
	}
	api, ok := life.(providers.LightsailStaticIPs)
	if !ok {
		return errors.New("Lightsail Static IP management is unavailable")
	}
	rot := op.Lightsail
	// A second server on the same AWS account competes for both the IP
	// allocation quota and the account's mutating request limit.
	account := strings.SplitN(s.AWSIdentity, ":", 6)
	lockKey := fmt.Sprint(s.ProviderAccountID)
	if len(account) == 6 {
		lockKey = account[1] + ":" + account[4]
	}
	release, err := o.lockLightsailAccount(ctx, lockKey)
	if err != nil {
		return err
	}
	defer release()

	if err := o.checkpointAWS(o.DB, s, op); err != nil {
		return err
	}
	savePhase := func(phase string) error {
		op.Phase = phase
		return o.checkpointAWS(o.DB, s, op)
	}
	rollback := func(cause error, retry bool) error {
		rot.Failure, rot.Retry = cause.Error(), retry
		r.Logf("warn", "Lightsail Static IP verification: %s", rot.Failure)
		return savePhase(lightsailDetachCandidate)
	}
	finished := false
	defer func() {
		if jobErr == nil || finished {
			return
		}
		s.Status = models.ServerAWSRecovery
		s.LastError = truncate(jobErr.Error(), 500)
		var err error
		if !rot.Suspended && (op.Phase == lightsailPrepare || (op.Phase == lightsailAllocate &&
			rot.Candidate.ARN == "" && rot.Request == nil)) {
			// A rejected quota/permission check before cutover leaves the
			// server and any existing published address available.
			s.Status, op.Phase = rot.PreviousStatus, "complete"
			rot.RetryAfter = time.Now().Add(lightsailFailureCooldown)
			err = o.checkpointAWS(o.DB, s, op, "status", "last_error")
		} else {
			err = o.DB.Model(s).Select("status", "last_error").Updates(s).Error
		}
		if err != nil {
			jobErr = errors.Join(jobErr, err)
		}
		r.PublishServer(s)
	}()

	targets, err := o.awsDestinations(s)
	if err != nil {
		return err
	}
	limit := max(1, o.Settings.Int(settings.RotateMaxAttempts))
	for {
		switch op.Phase {
		case lightsailPrepare:
			r.Step("inspect the current Lightsail IP")
			inst, err := inspectAWS(ctx, life, s)
			if err != nil {
				return err
			}
			if inst.Status != "running" || net.ParseIP(inst.IPv4).To4() == nil {
				return errors.New("the Lightsail instance must be running with public IPv4")
			}
			if inst.StaticIPv4 {
				ip, err := api.AttachedStaticIP(ctx, s.ProviderRef, s.AWSIdentity)
				if err != nil {
					return err
				}
				if ip.Address != inst.IPv4 || ip.Name == "" || ip.ARN == "" {
					return errors.New("Lightsail reports conflicting information about the current Static IP")
				}
				rot.Original = ip
				if err := o.rememberLightsailIP(s, ip, true); err != nil {
					return err
				}
			}
			rot.ManagedBefore = providers.LightsailStaticIP{Name: s.LightsailStaticIPName, ARN: s.LightsailStaticIPARN}
			op.OriginalIP = inst.IPv4
			if err := savePhase(lightsailAllocate); err != nil {
				return err
			}
		case lightsailAllocate:
			r.Step("allocate a Lightsail Static IP")
			if rot.Candidate.Name == "" {
				rot.Candidate.Name = fmt.Sprintf("microserver-%d-%s", s.ID, randomSuffix(12))
				op.Attempts++
				if err := o.checkpointAWS(o.DB, s, op); err != nil {
					return err
				}
			}
			if err := o.changeLightsailIP(ctx, api, s, op, providers.LightsailAllocateIP, &rot.Candidate); err != nil {
				// If AWS already reports another IP, let the operator reconnect to it.
				if errors.Is(err, providers.ErrLightsailStaticIPQuota) && op.OriginalIP == s.IPv4 && !rot.Suspended && rot.Original.Name == "" &&
					rot.Request == nil && rot.Candidate.ARN == "" {
					r.Logf("warn", "Lightsail Static IP quota reached; restarting to get a new dynamic public IPv4 from AWS")
					op.Lightsail, op.Attempts = nil, 0
					if err := savePhase("suspend"); err != nil {
						op.Lightsail, op.Phase = rot, lightsailAllocate
						return err
					}
					return nil
				}
				if !rot.Suspended || !errors.Is(err, providers.ErrLightsailIPRejected) {
					return err
				}
				rot.Failure, rot.Retry = err.Error(), false
				if err := savePhase(lightsailVerifyRollback); err != nil {
					return err
				}
				continue
			}
			if err := savePhase(lightsailSuspend); err != nil {
				return err
			}
		case lightsailSuspend:
			r.Step("suspend published Lightsail configs")
			rot.Suspended, s.Status, s.LastError = true, models.ServerRotating, ""
			if err := o.checkpointAWS(o.DB, s, op, "status", "last_error"); err != nil {
				return err
			}
			r.PublishServer(s)
			o.QueueSmartSync(false)
			o.QueueNodeSync()
			if err := o.suspendAWS(ctx, s, targets); err != nil {
				return err
			}
			if err := savePhase(lightsailDetachOriginal); err != nil {
				return err
			}
		case lightsailDetachOriginal:
			if rot.Original.Name != "" {
				r.Step("detach the previous Lightsail Static IP")
				if err := o.changeLightsailIP(ctx, api, s, op, providers.LightsailDetachIP, &rot.Original); err != nil {
					if !errors.Is(err, providers.ErrLightsailIPRejected) {
						return err
					}
					if err := rollback(err, false); err != nil {
						return err
					}
					continue
				}
			}
			if err := savePhase(lightsailAttachCandidate); err != nil {
				return err
			}
		case lightsailAttachCandidate:
			r.Step("attach the new Static IP to the running Lightsail instance")
			if err := o.changeLightsailIP(ctx, api, s, op, providers.LightsailAttachIP, &rot.Candidate); err != nil {
				if !errors.Is(err, providers.ErrLightsailIPRejected) {
					return err
				}
				if err := rollback(err, false); err != nil {
					return err
				}
				continue
			}
			if err := savePhase(lightsailVerify); err != nil {
				return err
			}
		case lightsailVerify:
			r.Step("verify the new Lightsail Static IP, SSH and 3x-ui")
			ip := rot.Candidate.Address
			if ip == op.OriginalIP || slices.Contains(op.Seen, ip) {
				if err := rollback(fmt.Errorf("Lightsail allocated an IPv4 already seen: %s", ip), true); err != nil {
					return err
				}
				continue
			}
			inst, err := o.awaitLightsailIPv4(ctx, life, api, s, rot.Candidate)
			if err != nil {
				if ctx.Err() != nil {
					return err
				}
				if err := rollback(err, false); err != nil {
					return err
				}
				continue
			}
			verifyCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			key, counts, verdict, err := o.verifyAWSAddress(verifyCtx, r, s, inst.IPv4)
			cancel()
			if err != nil || verdict != checker.Healthy {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err == nil {
					err = fmt.Errorf("could not verify Lightsail IPv4 %s: %s", ip, verdict)
				}
				if err := rollback(err, verdict == checker.Filtered); err != nil {
					return err
				}
				continue
			}
			if err := o.acceptAWSIP(s, op, inst.IPv4, key, counts); err != nil {
				return err
			}
			o.poolUse(s)
			r.PublishServer(s)
		case lightsailDetachCandidate:
			r.Step("detach the rejected Lightsail Static IP")
			if err := o.changeLightsailIP(ctx, api, s, op, providers.LightsailDetachIP, &rot.Candidate); err != nil {
				return err
			}
			if err := savePhase(lightsailRestoreOriginal); err != nil {
				return err
			}
		case lightsailRestoreOriginal:
			if rot.Original.Name != "" {
				r.Step("reattach the previous Lightsail Static IP")
				if err := o.changeLightsailIP(ctx, api, s, op, providers.LightsailAttachIP, &rot.Original); err != nil {
					return err
				}
			}
			if err := savePhase(lightsailReleaseFailed); err != nil {
				return err
			}
		case lightsailReleaseFailed:
			r.Step("release the rejected Lightsail Static IP")
			if err := o.changeLightsailIP(ctx, api, s, op, providers.LightsailReleaseIP, &rot.Candidate); err != nil {
				return err
			}
			op.Seen = append(op.Seen, rot.Candidate.Address)
			rot.Candidate = providers.LightsailStaticIP{}
			if rot.Retry && op.Attempts < limit {
				if err := savePhase(lightsailAllocate); err != nil {
					return err
				}
				continue
			}
			if err := savePhase(lightsailVerifyRollback); err != nil {
				return err
			}
		case lightsailVerifyRollback:
			r.Step("verify the restored Lightsail address")
			inst, err := o.awaitLightsailIPv4(ctx, life, api, s, rot.Original)
			if err != nil {
				return err
			}
			verifyCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			key, _, verdict, err := o.verifyAWSAddress(verifyCtx, r, s, inst.IPv4)
			cancel()
			if err != nil {
				return err
			}
			if verdict != checker.Healthy {
				if err := savePhase(lightsailRetry); err != nil {
					return err
				}
				return fmt.Errorf("%s; the restored Lightsail IP %s is %s", rot.Failure, inst.IPv4, verdict)
			}
			old := s.IPv4
			if old != inst.IPv4 {
				s.IPv4, s.IPSince = inst.IPv4, timeNow()
			}
			s.SSHHostKey = key
			op.Phase = lightsailPublishRollback
			if err := o.checkpointAWS(o.DB, s, op, "ipv4", "ip_since", "ssh_host_key"); err != nil {
				return err
			}
			if old != "" && old != s.IPv4 {
				o.poolRetire(s, old, "", false, false, false, "Lightsail restored a different public IPv4")
			}
			o.poolUse(s)
		case lightsailRetry:
			op.Attempts = 0
			op.Seen = nil
			rot.Candidate = providers.LightsailStaticIP{}
			if err := savePhase(lightsailAllocate); err != nil {
				return err
			}
		case "publish":
			if err := confirmLightsailPublicationIP(ctx, life, api, s, rot.Candidate); err != nil {
				return err
			}
			if err := o.publishAWSAddress(ctx, r, s, op, targets); err != nil {
				return err
			}
			op.Phase = lightsailCleanup
			// Persist the destination address before cleanup so a retry here
			// cannot move or activate the same remote configs again.
			if err := o.checkpointAWS(o.DB, s, op, "uploaded_ip"); err != nil {
				return err
			}
		case lightsailCleanup:
			if rot.ManagedBefore.ARN != "" && rot.ManagedBefore.ARN != rot.Candidate.ARN {
				r.Step("release the previous microServer Static IP")
				if err := o.changeLightsailIP(ctx, api, s, op, providers.LightsailReleaseIP, &rot.ManagedBefore); err != nil {
					return err
				}
			}
			if op.OriginalIP != "" && op.OriginalIP != s.IPv4 {
				kept := rot.Original.ARN != "" && rot.Original.ARN != rot.ManagedBefore.ARN
				note := "Lightsail released the previous address"
				if kept {
					note = "Lightsail kept the manually allocated Static IP"
				}
				o.poolRetire(s, op.OriginalIP, "", kept, rot.PreviousStatus == models.ServerFiltered, false, note)
			}
			if err := o.finishLightsailRotation(r, s, op); err != nil {
				return err
			}
			return nil
		case lightsailPublishRollback:
			if err := confirmLightsailPublicationIP(ctx, life, api, s, rot.Original); err != nil {
				return err
			}
			if err := o.publishAWSAddress(ctx, r, s, op, targets); err != nil {
				return err
			}
			rot.RetryAfter = time.Now().Add(lightsailFailureCooldown)
			if err := o.finishLightsailRotation(r, s, op); err != nil {
				return err
			}
			finished = true
			return fmt.Errorf("Lightsail rotation failed and service was restored: %s", rot.Failure)
		default:
			return fmt.Errorf("unexpected Lightsail rotation phase %q", op.Phase)
		}
	}
}

func confirmLightsailPublicationIP(ctx context.Context, life providers.AWSLifecycle, api providers.LightsailStaticIPs, s *models.Server, expected providers.LightsailStaticIP) error {
	inst, ready, err := inspectLightsailPublicIPv4(ctx, life, api, s, expected)
	if err != nil {
		return err
	}
	if !ready || inst.IPv4 != s.IPv4 {
		return errors.New("the verified Lightsail address changed before publication")
	}
	return nil
}

func (o *Orchestrator) finishLightsailRotation(r *jobs.Run, s *models.Server, op *awsOperation) error {
	s.Status, s.LastError, op.Phase = models.ServerActive, "", "complete"
	if err := o.checkpointAWS(o.DB, s, op, "status", "last_error", "uploaded_ip"); err != nil {
		return err
	}
	o.awsAddressPublished(r, s)
	o.QueueSmartSync(false)
	o.QueueNodeSync()
	return nil
}

const (
	lightsailIPv4WaitTimeout = 2 * time.Minute
	lightsailIPv4ReadTimeout = 30 * time.Second
)

func (o *Orchestrator) awaitLightsailIPv4(ctx context.Context, life providers.AWSLifecycle, api providers.LightsailStaticIPs, s *models.Server, expected providers.LightsailStaticIP) (providers.AWSInstance, error) {
	wait, cancel := context.WithTimeout(ctx, lightsailIPv4WaitTimeout)
	defer cancel()
	var last providers.AWSInstance
	var lastReadErr error
	for wait.Err() == nil {
		inst, ready, err := inspectLightsailPublicIPv4(wait, life, api, s, expected)
		if ctx.Err() != nil {
			return inst, ctx.Err()
		}
		if ready {
			return inst, nil
		}
		if err != nil && !lightsailAddressReadTimedOut(err) {
			return inst, err
		}
		if inst.Identity != "" {
			last = inst
		}
		lastReadErr = err
		_ = sleep(wait, min(3*time.Second, o.RetryDelay))
	}
	if ctx.Err() != nil {
		return last, ctx.Err()
	}
	want := "a dynamic IPv4"
	if expected.Name != "" {
		want = fmt.Sprintf("Static IP %s (%s) attached", expected.Name, expected.Address)
	}
	observation := "AWS instance state could not be read"
	if last.Identity != "" {
		observation = fmt.Sprintf("last instance IPv4 %q with static=%t", last.IPv4, last.StaticIPv4)
	}
	if lastReadErr != nil {
		observation += "; last AWS read failed: " + lastReadErr.Error()
	}
	return last, fmt.Errorf("waiting for the public IPv4 on Lightsail (expected %s, %s): %w", want, observation, wait.Err())
}

func lightsailAddressReadTimedOut(err error) bool {
	var timeout net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout())
}

func inspectLightsailPublicIPv4(ctx context.Context, life providers.AWSLifecycle, api providers.LightsailStaticIPs, s *models.Server, expected providers.LightsailStaticIP) (providers.AWSInstance, bool, error) {
	read, cancel := context.WithTimeout(ctx, lightsailIPv4ReadTimeout)
	inst, err := inspectAWS(read, life, s)
	cancel()
	if err != nil && !(inst.Identity == s.AWSIdentity && inst.Issue == providers.AWSNoPublicIPv4) {
		return inst, false, err
	}
	if inst.Status != "running" {
		return inst, false, errors.New("the original Lightsail instance is no longer running")
	}
	if expected == (providers.LightsailStaticIP{}) {
		return inst, !inst.StaticIPv4 && net.ParseIP(inst.IPv4).To4() != nil, nil
	}
	if expected.Name == "" || expected.ARN == "" || net.ParseIP(expected.Address).To4() == nil {
		return inst, false, errors.New("the saved Lightsail Static IP is incomplete")
	}

	// The instance can report stale IP fields after the Static IP resource
	// shows the attachment. Use the resource to verify the exact binding.
	_, instance, _ := strings.Cut(s.ProviderRef, "/")
	read, cancel = context.WithTimeout(ctx, lightsailIPv4ReadTimeout)
	actual, _, attached, err := observeLightsailIP(read, api, s, instance, providers.LightsailAttachIP, expected)
	cancel()
	if err != nil {
		return inst, false, fmt.Errorf("check attachment of Lightsail Static IP %s: %w", expected.Name, err)
	}
	if actual.Address != expected.Address {
		return inst, false, fmt.Errorf("Lightsail Static IP %s changed address from %s to %s", expected.Name, expected.Address, actual.Address)
	}
	if attached {
		inst.IPv4, inst.StaticIPv4, inst.Issue = actual.Address, true, ""
	}
	return inst, attached, nil
}

func (o *Orchestrator) lockLightsailAccount(ctx context.Context, key string) (func(), error) {
	value, _ := o.lightsailAccountLocks.LoadOrStore(key, make(chan struct{}, 1))
	lock := value.(chan struct{})
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
