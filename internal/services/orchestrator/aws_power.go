package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/checker"
	"microserver/internal/services/destination"
	"microserver/internal/services/providers"
	"microserver/internal/services/settings"
	"microserver/internal/services/xui"
)

type awsPowerParams struct {
	Action      string `json:"action"`
	UseStaticIP bool   `json:"use_static_ip,omitempty"`
	Ref         string `json:"ref,omitempty"`
	Identity    string `json:"identity,omitempty"`
}

type awsOperation struct {
	JobID             uint
	Action            string
	Phase             string
	OriginalIP        string
	Attempts          int
	Seen              []string
	Moved             []uint
	Moving            uint
	Lightsail         *lightsailRotation `json:",omitempty"`
	Provision         *lightsailLaunch   `json:",omitempty"`
	ReconnectFiltered bool               `json:",omitempty"`
}

func (o *Orchestrator) awsLock(id uint) func() {
	m := o.awsMutex(id)
	m.Lock()
	return m.Unlock
}

func (o *Orchestrator) awsMutex(id uint) *sync.Mutex {
	l, _ := o.awsServerLocks.LoadOrStore(id, &sync.Mutex{})
	return l.(*sync.Mutex)
}

func (o *Orchestrator) QueueAWSPower(s *models.Server, action, source string) (*models.Job, error) {
	if !s.IsAWS() {
		return nil, providers.ErrAWSAttachOnly
	}
	o.awsQueueMu.Lock()
	defer o.awsQueueMu.Unlock()
	var current models.Server
	if err := o.DB.Preload("ProviderAccount").First(&current, s.ID).Error; err != nil {
		return nil, err
	}
	if current.ProviderAccount == nil || !current.ProviderAccount.Enabled || current.Status == models.ServerDeleted || current.Status == models.ServerDeleting {
		return nil, errors.New("AWS server or provider account is unavailable")
	}
	var pending models.Job
	err := o.DB.Where("server_id = ? AND kind = ? AND status IN ?", s.ID, KindAWSPower, []string{models.JobQueued, models.JobRunning}).First(&pending).Error
	if err == nil {
		var params awsPowerParams
		if json.Unmarshal([]byte(pending.Params), &params) == nil && params.Action == "reconnect" {
			return nil, errors.New("اتصال دوباره از AWS در صف یا در حال بررسی است")
		}
		return &pending, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	switch current.Status {
	case models.ServerActive, models.ServerFiltered:
		if action != "stop" && action != "rotate" && action != "traffic" {
			return nil, errors.New("AWS server is already running")
		}
	case models.ServerStopped:
		if action != "start" {
			return nil, errors.New("AWS server is stopped; choose Start")
		}
	case models.ServerAWSRecovery, models.ServerStopping, models.ServerStarting, models.ServerRotating:
		if action != "resume" {
			return nil, errors.New("resume the pending AWS operation first")
		}
	default:
		return nil, errors.New("AWS power action is unavailable in this state")
	}
	useStaticIP := current.ProviderAccount.Type == "aws_lightsail" && current.ProviderAccount.LightsailStaticIPRotation && (action == "rotate" || action == "traffic")
	if useStaticIP && source == "auto" && current.AWSOperation != "" {
		var previous awsOperation
		if json.Unmarshal([]byte(current.AWSOperation), &previous) == nil && previous.Lightsail != nil && time.Now().Before(previous.Lightsail.RetryAfter) {
			return nil, errors.New("automatic Lightsail rotation is paused after a failed attempt; check the last job")
		}
	}
	return o.Engine.Enqueue(KindAWSPower, &s.ID, awsPowerParams{Action: action, UseStaticIP: useStaticIP}, source)
}

func (o *Orchestrator) checkpointAWS(db *gorm.DB, s *models.Server, op *awsOperation, columns ...string) error {
	data, err := json.Marshal(op)
	if err != nil {
		return err
	}
	s.AWSOperation = string(data)
	return db.Model(s).Select(append(columns, "aws_operation")).Updates(s).Error
}

func (o *Orchestrator) awsPower(ctx context.Context, r *jobs.Run) (jobErr error) {
	if r.Job.ServerID == nil {
		return errors.New("AWS job requires a server")
	}
	unlock := o.awsLock(*r.Job.ServerID)
	defer unlock()
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if !s.IsAWS() || !s.ProviderAccount.Enabled || s.Status == models.ServerDeleted || s.Status == models.ServerDeleting {
		return errors.New("AWS server or provider account is unavailable")
	}
	var p awsPowerParams
	if err := r.Params(&p); err != nil {
		return err
	}
	var op awsOperation
	if s.AWSOperation != "" {
		if err := json.Unmarshal([]byte(s.AWSOperation), &op); err != nil {
			return err
		}
	}
	if op.JobID == r.Job.ID && (op.Phase == "complete" || op.Phase == "paused") {
		return nil
	}
	switch p.Action {
	case "attach":
		if s.AWSSetup == "" || (op.JobID != 0 && op.JobID != r.Job.ID) {
			return errors.New("there is no AWS attachment to initialize")
		}
		if op.JobID == 0 {
			op = awsOperation{JobID: r.Job.ID, Action: "attach", Phase: "bootstrap"}
		}
	case "reconnect":
		if op.JobID != r.Job.ID {
			if err := o.prepareLightsailReconnect(ctx, r, s, p, &op); err != nil {
				return err
			}
		}
	case "stop", "rotate", "traffic":
		if op.JobID != r.Job.ID {
			if op.Phase != "" && op.Phase != "complete" {
				return errors.New("an AWS operation already exists")
			}
			op = awsOperation{JobID: r.Job.ID, Action: p.Action, Phase: "suspend", OriginalIP: s.IPv4}
			if p.UseStaticIP && s.ProviderAccount.Type == "aws_lightsail" && p.Action != "stop" {
				op.Phase = lightsailPrepare
				op.Lightsail = &lightsailRotation{PreviousStatus: s.Status}
			}
		}
	case "start":
		if op.JobID != r.Job.ID {
			if s.Status != models.ServerStopped || (op.Phase != "" && op.Phase != "paused") {
				return errors.New("AWS server is not stopped")
			}
			op.JobID, op.Action, op.Phase = r.Job.ID, p.Action, "start"
			if op.OriginalIP == "" {
				op.OriginalIP = s.IPv4
			}
		}
	case "resume":
		if op.Phase == "" && s.AWSSetup != "" && s.Status == models.ServerStarting {
			op = awsOperation{Action: "attach", Phase: "bootstrap"}
		}
		if op.Phase == "" || op.Phase == "complete" || op.Phase == "paused" {
			return errors.New("there is no AWS operation to resume")
		}
		op.JobID = r.Job.ID
	default:
		return errors.New("unknown AWS power action")
	}
	if op.Lightsail != nil {
		if err := o.rotateLightsailIP(ctx, r, s, &op); err != nil || op.Lightsail != nil {
			return err
		}
	}
	limit := max(1, o.Settings.Int(settings.RotateMaxAttempts))
	if op.Phase == "exhausted" && p.Action == "resume" {
		op.Attempts, op.Seen, op.Phase = 0, nil, "stop"
	}
	previousStatus := s.Status
	s.Status, s.LastError = models.ServerRotating, ""
	if op.Action == "stop" {
		s.Status = models.ServerStopping
	}
	if op.Action == "start" || op.Action == "attach" || op.Action == "reconnect" {
		s.Status = models.ServerStarting
	}
	if err := o.checkpointAWS(o.DB, s, &op, "status", "last_error"); err != nil {
		return err
	}
	r.PublishServer(s)
	o.QueueSmartSync(false)
	o.QueueNodeSync()
	noChange := false
	defer func() {
		if jobErr == nil || noChange {
			return
		}
		s.Status, s.LastError = models.ServerAWSRecovery, truncate(jobErr.Error(), 500)
		if err := o.DB.Model(s).Select("status", "last_error").Updates(s).Error; err != nil {
			jobErr = errors.Join(jobErr, err)
		}
		r.PublishServer(s)
	}()
	life, err := o.awsClient(s.ProviderAccount)
	if err != nil {
		return err
	}
	targets, err := o.awsDestinations(s)
	if err != nil {
		return err
	}
	savePhase := func(phase string) error {
		op.Phase = phase
		return o.checkpointAWS(o.DB, s, &op)
	}
	for {
		switch op.Phase {
		case lightsailCreate, lightsailWait:
			if err := o.launchLightsail(ctx, r, s, &op); err != nil {
				return err
			}
		case "bootstrap":
			return o.bootstrapAWS(ctx, r, s, life, &op)
		case "suspend":
			r.Step("suspend published AWS configs")
			current, err := inspectAWS(ctx, life, s)
			if err != nil {
				return err
			}
			if current.StaticIPv4 && op.Action != "stop" {
				s.Status = previousStatus
				if s.Status != models.ServerActive && s.Status != models.ServerFiltered {
					s.Status = models.ServerActive
				}
				op.Phase = "complete"
				if err := o.checkpointAWS(o.DB, s, &op, "status"); err != nil {
					return err
				}
				noChange = true
				r.PublishServer(s)
				return errors.New("برای تعویض این Static IP، روش تعویض Static IP را در حساب Lightsail فعال کنید")
			}
			if current.IPv4 != "" && current.IPv4 != op.OriginalIP {
				if op.OriginalIP != "" && !slices.Contains(op.Seen, op.OriginalIP) {
					op.Seen = append(op.Seen, op.OriginalIP)
				}
				op.OriginalIP = current.IPv4
			}
			if err := o.suspendAWS(ctx, s, targets); err != nil {
				return err
			}
			if err := savePhase("stop"); err != nil {
				return err
			}
		case "stop":
			r.Step("stop the existing AWS instance")
			if err := o.awaitAWS(ctx, life, s, false); err != nil {
				return err
			}
			if op.Action == "stop" {
				s.Status, s.OnlineCount = models.ServerStopped, 0
				op.Phase = "paused"
				if err := o.checkpointAWS(o.DB, s, &op, "status", "online_count"); err != nil {
					return err
				}
				r.PublishServer(s)
				return nil
			}
			if err := savePhase("start"); err != nil {
				return err
			}
		case "start":
			r.Step("start the same AWS instance")
			if err := o.awaitAWS(ctx, life, s, true); err != nil {
				return err
			}
			op.Attempts++
			phase := "verify"
			if s.AWSSetup != "" {
				phase = "bootstrap"
			}
			if err := savePhase(phase); err != nil {
				return err
			}
		case "verify":
			r.Step("verify AWS public IPv4 and 3x-ui")
			inst, err := inspectRunningAWS(ctx, life, s)
			if err != nil {
				return err
			}
			r.Info("AWS reports public IPv4 %s for the running instance", inst.IPv4)
			lightsailManualStart := op.Action == "start" && s.IsLightsail()
			if lightsailManualStart {
				if err := o.saveLightsailIPv4(r, s, inst.IPv4); err != nil {
					return err
				}
			}
			badIP := !lightsailManualStart && (inst.IPv4 == op.OriginalIP || slices.Contains(op.Seen, inst.IPv4))
			var key string
			var counts []xui.Inbound
			if !badIP {
				var verdict string
				key, counts, verdict, err = o.checkAWSAddress(ctx, r, s, inst.IPv4, op.Action == "start")
				if err != nil {
					return err
				}
				switch verdict {
				case checker.Healthy:
				case checker.Filtered:
					badIP = true
				default:
					return fmt.Errorf("could not verify AWS IP %s: %s", inst.IPv4, verdict)
				}
			}
			if badIP {
				if lightsailManualStart {
					s.SSHHostKey = key
					s.Status, s.LastError = models.ServerFiltered, fmt.Sprintf("Lightsail IPv4 %s is filtered", inst.IPv4)
					op.Phase = "complete"
					if err := o.checkpointAWS(o.DB, s, &op, "ssh_host_key", "status", "last_error"); err != nil {
						return err
					}
					r.Logf("warn", "%s", s.LastError)
					r.PublishServer(s)
					return nil
				}
				op.Seen = append(op.Seen, inst.IPv4)
				if op.Attempts >= limit {
					if err := savePhase("exhausted"); err != nil {
						return err
					}
					return fmt.Errorf("no fresh reachable AWS IPv4 after %d attempts", op.Attempts)
				}
				if err := savePhase("stop"); err != nil {
					return err
				}
				continue
			}
			old := s.IPv4
			if err := o.acceptAWSIP(s, &op, inst.IPv4, key, counts); err != nil {
				return err
			}
			if old != "" && old != s.IPv4 {
				o.poolRetire(s, old, "", false, false, false, "AWS IPv4 released on stop")
			}
			o.poolUse(s)
			r.PublishServer(s)
		case "publish":
			if err := o.publishAWSAddress(ctx, r, s, &op, targets); err != nil {
				return err
			}
			s.Status, s.LastError = models.ServerActive, ""
			if op.ReconnectFiltered {
				s.Status = models.ServerFiltered
			}
			op.Phase = "complete"
			if err := o.checkpointAWS(o.DB, s, &op, "status", "last_error", "uploaded_ip"); err != nil {
				return err
			}
			o.awsAddressPublished(r, s)
			return nil
		default:
			return fmt.Errorf("unexpected AWS phase %q", op.Phase)
		}
	}
}

func (o *Orchestrator) verifyAWSAddress(ctx context.Context, r *jobs.Run, s *models.Server, ip string) (string, []xui.Inbound, string, error) {
	return o.checkAWSAddress(ctx, r, s, ip, false)
}

func (o *Orchestrator) checkAWSAddress(ctx context.Context, r *jobs.Run, s *models.Server, ip string, applyNetwork bool) (string, []xui.Inbound, string, error) {
	candidate := *s
	candidate.IPv4 = ip
	remote, key, err := o.Connect(ctx, &candidate)
	if err != nil {
		return "", nil, "", err
	}
	counts, err := o.PanelFor(&candidate, remote).ListInbounds(ctx)
	remote.Close()
	if err != nil {
		return "", nil, "", fmt.Errorf("3x-ui: %w", err)
	}
	if applyNetwork && lightsailNetworkEnabled(&candidate) {
		ports, err := o.matchLightsailInbounds(&candidate, counts)
		if err := o.reconcileLightsailNetwork(ctx, r, &candidate, ports, false, err); err != nil {
			return "", nil, "", err
		}
		r.Step("verify AWS public IPv4 and 3x-ui")
	}
	port := o.checkPort(&candidate)
	if candidate.AppliedHash == "" {
		for _, in := range counts {
			if in.Enable && in.Protocol != "hysteria" {
				port = in.Port
				break
			}
		}
	}
	result := o.Check(ctx, ip, port)
	o.recordCheck(r, &candidate, result)
	return key, counts, result.Verdict, nil
}

func (o *Orchestrator) publishAWSAddress(ctx context.Context, r *jobs.Run, s *models.Server, op *awsOperation, targets []NamedDest) error {
	r.Step("update DNS and restore AWS configs")
	if err := o.syncDNS(ctx, r, s); err != nil {
		return err
	}
	return o.restoreAWS(ctx, s, op, targets)
}

func (o *Orchestrator) awsAddressPublished(r *jobs.Run, s *models.Server) {
	r.PublishServer(s)
	o.queueAWSFirstUpload(r, s)
	if s.Role == models.RoleNode && s.AppliedHash != "" {
		if _, err := o.Engine.Enqueue(KindNodeJoin, &s.ID, struct{}{}, r.Job.Source); err != nil {
			r.Logf("warn", "node: %v", err)
		}
	}
}

func inspectAWS(ctx context.Context, life providers.AWSLifecycle, s *models.Server) (providers.AWSInstance, error) {
	i, err := life.Inspect(ctx, s.ProviderRef)
	if err != nil {
		return i, err
	}
	if i.Identity != s.AWSIdentity {
		return i, errors.New("AWS instance identity changed")
	}
	if i.Issue != "" {
		return i, errors.New(i.Issue)
	}
	return i, nil
}

func inspectRunningAWS(ctx context.Context, life providers.AWSLifecycle, s *models.Server) (providers.AWSInstance, error) {
	inst, err := inspectAWS(ctx, life, s)
	if err != nil {
		return inst, err
	}
	if inst.Status != "running" || net.ParseIP(inst.IPv4).To4() == nil {
		return inst, fmt.Errorf("AWS instance is %s or has no public IPv4", inst.Status)
	}
	return inst, nil
}

// Store the provider's address before opening SSH. Published configs still use
// UploadedIP until their move has succeeded.
func (o *Orchestrator) saveLightsailIPv4(r *jobs.Run, s *models.Server, ip string) error {
	old := s.IPv4
	if old == ip {
		return nil
	}
	s.IPv4, s.IPSince = ip, timeNow()
	if old != "" {
		s.RotateCount++
	}
	if err := o.DB.Model(s).Select("ipv4", "ip_since", "rotate_count").Updates(s).Error; err != nil {
		return err
	}
	if old != "" {
		o.poolRetire(s, old, "", false, false, false, "Lightsail public IPv4 changed")
	}
	o.poolUse(s)
	r.PublishServer(s)
	return nil
}

func (o *Orchestrator) awaitAWS(ctx context.Context, life providers.AWSLifecycle, s *models.Server, start bool) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	sent := false
	for {
		i, err := inspectAWS(ctx, life, s)
		if err != nil && !(start && i.Identity == s.AWSIdentity && i.Issue == providers.AWSNoPublicIPv4) {
			return err
		}
		switch i.Status {
		case "running":
			if start && net.ParseIP(i.IPv4).To4() != nil {
				return nil
			}
			if !start && !sent {
				if err := life.Stop(ctx, s.ProviderRef, s.AWSIdentity); err != nil {
					return err
				}
				sent = true
			}
		case "stopped":
			if !start {
				return nil
			}
			if !sent {
				if err := life.Start(ctx, s.ProviderRef, s.AWSIdentity); err != nil {
					return err
				}
				sent = true
			}
		case "pending", "stopping":
		default:
			return fmt.Errorf("unexpected AWS instance state %q", i.Status)
		}
		if err := sleep(ctx, min(3*time.Second, o.RetryDelay)); err != nil {
			return err
		}
	}
}

func (o *Orchestrator) acceptAWSIP(s *models.Server, op *awsOperation, ip, key string, counts []xui.Inbound) error {
	next, progress := *s, *op
	err := o.DB.Transaction(func(tx *gorm.DB) error {
		if next.IPv4 != ip {
			if next.IPv4 != "" {
				next.RotateCount++
			}
			next.IPSince = timeNow()
		}
		next.IPv4, next.SSHHostKey = ip, key
		next.OnlineCount = 0
		columns := []string{"ipv4", "ip_since", "ssh_host_key", "rotate_count", "online_count"}
		if progress.Lightsail != nil {
			next.LightsailStaticIPName, next.LightsailStaticIPARN = progress.Lightsail.Candidate.Name, progress.Lightsail.Candidate.ARN
			columns = append(columns, "lightsail_static_ip_name", "lightsail_static_ip_arn")
		}
		if progress.Action == "traffic" {
			if err := resetAWSStats(tx, next.ID, counts); err != nil {
				return err
			}
			next.TrafficUp, next.TrafficDown = 0, 0
			columns = append(columns, "traffic_up", "traffic_down")
		}
		progress.Phase = "publish"
		return o.checkpointAWS(tx, &next, &progress, columns...)
	})
	if err == nil {
		*s, *op = next, progress
	}
	return err
}

func awsPublished(s *models.Server) (map[uint][]bool, error) {
	list := map[uint][]bool{}
	if s.AWSPublications == "" {
		return list, nil
	}
	err := json.Unmarshal([]byte(s.AWSPublications), &list)
	return list, err
}

func (o *Orchestrator) awsDestinations(s *models.Server) ([]NamedDest, error) {
	ids, err := awsPublished(s)
	if err != nil {
		return nil, err
	}
	var out []NamedDest
	for _, d := range o.Dests() {
		if ads, ok := ids[d.ID]; ok {
			d.Ads = ads
			out = append(out, d)
			delete(ids, d.ID)
		}
	}
	if len(ids) != 0 {
		var rows []models.Destination
		for id := range ids {
			var row models.Destination
			if err := o.DB.First(&row, id).Error; err == nil {
				rows = append(rows, row)
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, err
			}
		}
		for _, row := range rows {
			out = append(out, NamedDest{ID: row.ID, Name: row.Name, Ads: ids[row.ID],
				Destination: destination.NewVPNPanel(row.URL, row.Email, string(row.Password))})
		}
	}
	return out, nil
}

func (o *Orchestrator) awsOwnsAddress(s *models.Server, address string) error {
	if address == "" {
		return nil
	}
	var n int64
	err := o.DB.Model(&models.Server{}).
		Where("id <> ? AND status <> ? AND (uploaded_ip = ? OR hostname = ? OR cdn_hostname = ? OR ipv4 = ?)", s.ID, models.ServerDeleted, address, address, address, address).
		Count(&n).Error
	if err != nil {
		return err
	}
	if n != 0 {
		return fmt.Errorf("published address %s is also in use by another server", address)
	}
	return nil
}

func (o *Orchestrator) suspendAWS(ctx context.Context, s *models.Server, targets []NamedDest) error {
	o.publicationMu.Lock()
	defer o.publicationMu.Unlock()
	if s.AdsOnly {
		if s.PanelRemovedAt != nil {
			return nil
		}
		return o.suspendAdsOnlyDirect(ctx, s)
	}
	if len(targets) == 0 {
		return nil
	}
	for _, addr := range []string{s.UploadedIP, s.CDNHostname} {
		if err := o.awsOwnsAddress(s, addr); err != nil {
			return err
		}
	}
	for _, d := range targets {
		if err := setAWSActive(ctx, s, d, s.UploadedIP, false); err != nil {
			return fmt.Errorf("%s: %w", d.Name, err)
		}
	}
	return nil
}

type inactiveAddressMover interface {
	ReplaceAddressInactive(context.Context, string, string, string) (*destination.ReplaceResult, error)
}

func (o *Orchestrator) restoreAWS(ctx context.Context, s *models.Server, op *awsOperation, targets []NamedDest) error {
	o.publicationMu.Lock()
	defer o.publicationMu.Unlock()
	if s.AdsOnly {
		if s.PanelRemovedAt != nil {
			return nil
		}
		return o.refreshAdsOnlyDirect(ctx, s, s.UploadedIP, true, nil)
	}
	old, next := s.UploadedIP, LinkHost(s)
	if len(targets) != 0 {
		for _, addr := range []string{next, s.CDNHostname} {
			if err := o.awsOwnsAddress(s, addr); err != nil {
				return err
			}
		}
	}
	// Stage the address in every destination before bringing any of them back.
	if old != "" && old != next {
		for _, d := range targets {
			if slices.Contains(op.Moved, d.ID) {
				continue
			}
			if err := o.awsOwnsAddress(s, old); err != nil {
				return err
			}
			mover, ok := d.Destination.(inactiveAddressMover)
			if !ok {
				return fmt.Errorf("%s cannot move inactive configs", d.Name)
			}
			moving := op.Moving == d.ID
			op.Moving = d.ID
			if err := o.checkpointAWS(o.DB, s, op); err != nil {
				return err
			}
			res, err := mover.ReplaceAddressInactive(ctx, old, next, destinationMoveCountry(s))
			if errors.Is(err, destination.ErrNoNodes) && moving {
				// The move may have committed before we recorded its result.
				err = d.SetActive(ctx, next, false)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", d.Name, err)
			}
			if res != nil && res.Skipped > 0 {
				return fmt.Errorf("%s: %d configs could not be moved", d.Name, res.Skipped)
			}
			op.Moved = append(op.Moved, d.ID)
			op.Moving = 0
			if err := o.checkpointAWS(o.DB, s, op); err != nil {
				return err
			}
		}
	}
	for i, d := range targets {
		if err := setAWSActive(ctx, s, d, next, true); err != nil {
			// Some panels may already have activated their rows. Restore their
			// suspended state before returning a retryable publication error.
			retryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			result := fmt.Errorf("%s: %w", d.Name, err)
			for _, attempted := range targets[:i+1] {
				if rollbackErr := setAWSActive(retryCtx, s, attempted, next, false); rollbackErr != nil {
					result = errors.Join(result, fmt.Errorf("%s: could not restore suspended state: %w", attempted.Name, rollbackErr))
				}
			}
			cancel()
			return result
		}
	}
	if old != "" {
		s.UploadedIP = next
	}
	return nil
}

func setAWSActive(ctx context.Context, s *models.Server, d NamedDest, addr string, active bool) error {
	for _, target := range []string{addr, s.CDNHostname} {
		if target == "" {
			continue
		}
		if err := d.SetActive(ctx, target, active); err != nil {
			return err
		}
		if addr == s.CDNHostname {
			break
		}
	}
	if s.CDNHostname != "" {
		if byHost, ok := d.Destination.(HostDestination); ok {
			if err := byHost.SetActiveHost(ctx, s.CDNHostname, active); err != nil && !errors.Is(err, destination.ErrNoHostRoute) {
				return err
			}
		}
	}
	return nil
}

func awsCanUsePanel(s *models.Server) bool {
	return s.ProviderAccount != nil && s.ProviderAccount.Enabled &&
		(s.Status == models.ServerActive || s.Status == models.ServerFiltered)
}
