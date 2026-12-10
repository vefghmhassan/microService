package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
)

func lightsailReconnectAvailable(s *models.Server, ref string) error {
	if !s.IsLightsail() || !s.ProviderAccount.Enabled || s.XUIPort == 0 || s.AWSSetup != "" {
		return errors.New("اتصال دوباره برای سرور Lightsail با پنل آماده و حساب فعال در دسترس است")
	}
	switch s.Status {
	case models.ServerActive, models.ServerFiltered, models.ServerStopped, models.ServerAWSRecovery, models.ServerError:
	default:
		return errors.New("ابتدا منتظر پایان عملیات فعلی سرور بمانید")
	}
	region, name, ok := strings.Cut(ref, "/")
	if !ok || region != s.Region || name == "" || strings.Contains(name, "/") {
		return errors.New("یک نمونه از منطقهٔ فعلی سرور انتخاب کنید")
	}
	return nil
}

func (o *Orchestrator) QueueLightsailReconnect(id uint, ref, identity, source string) (*models.Job, error) {
	o.awsQueueMu.Lock()
	defer o.awsQueueMu.Unlock()
	var s models.Server
	if err := o.DB.Preload("ProviderAccount").First(&s, id).Error; err != nil {
		return nil, err
	}
	if err := lightsailReconnectAvailable(&s, ref); err != nil {
		return nil, err
	}
	purge, err := o.pendingAWSPurge(s.ProviderAccountID)
	if err != nil {
		return nil, err
	}
	if purge != nil {
		return nil, ErrAWSPurgePending
	}
	var pending int64
	if err := o.DB.Model(&models.Job{}).Where("server_id = ? AND kind IN ? AND status IN ?", id,
		[]string{KindAWSPower, KindAWSDetach}, []string{models.JobQueued, models.JobRunning}).Count(&pending).Error; err != nil {
		return nil, err
	}
	if pending != 0 {
		return nil, errors.New("عملیات دیگری برای این سرور AWS در صف یا در حال اجراست")
	}
	return o.Engine.Enqueue(KindAWSPower, &id, awsPowerParams{Action: "reconnect", Ref: ref, Identity: identity}, source)
}

// Verify the selected instance and panel before checkpointing any server changes.
func (o *Orchestrator) prepareLightsailReconnect(ctx context.Context, r *jobs.Run, s *models.Server, p awsPowerParams, op *awsOperation) error {
	if err := lightsailReconnectAvailable(s, p.Ref); err != nil {
		return err
	}
	switch op.Phase {
	case "", "complete", "paused":
	case "verify", "exhausted":
		if op.Lightsail == nil && p.Identity == s.AWSIdentity {
			break
		}
		fallthrough
	default:
		return errors.New("ابتدا عملیات نیمه‌تمام AWS را ادامه دهید")
	}

	r.Step("read the selected instance from Lightsail")
	life, err := o.awsClient(s.ProviderAccount)
	if err != nil {
		return err
	}
	next := *s
	next.ProviderRef, next.AWSIdentity = p.Ref, p.Identity
	inst, err := inspectRunningAWS(ctx, life, &next)
	if err != nil {
		return err
	}
	if err := o.awsOwnsAddress(s, inst.IPv4); err != nil {
		return err
	}
	var registered int64
	if err := o.DB.WithContext(ctx).Model(&models.Server{}).Where("id <> ? AND aws_identity = ?", s.ID, p.Identity).Count(&registered).Error; err != nil {
		return err
	}
	if registered != 0 {
		return ErrAWSRegistered
	}

	r.Step("verify saved SSH credentials and 3x-ui")
	newInstance := next.AWSIdentity != s.AWSIdentity
	next.IPv4 = inst.IPv4
	if newInstance {
		next.SSHHostKey = ""
	}
	if err := pinAWSHost(ctx, life, &next); err != nil {
		return err
	}
	verify, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	remote, hostKey, err := o.Connect(verify, &next)
	if err != nil {
		return awsSSHError(err)
	}
	defer remote.Close()
	if _, err := o.PanelFor(&next, remote).ListInbounds(verify); err != nil {
		return fmt.Errorf("اتصال به 3x-ui از طریق SSH ناموفق بود: %w", err)
	}
	confirmed, err := inspectRunningAWS(verify, life, &next)
	if err != nil {
		return err
	}
	if confirmed.IPv4 != next.IPv4 {
		return errors.New("IP نمونه هنگام تأیید تغییر کرد. دوباره تلاش کنید")
	}

	next.SSHHostKey = hostKey
	next.Status, next.LastError = models.ServerStarting, ""
	changedIP := s.IPv4 != next.IPv4
	columns := []string{"provider_ref", "aws_identity", "ipv4", "ssh_host_key", "status", "last_error"}
	if changedIP {
		next.IPSince = timeNow()
		if s.IPv4 != "" {
			next.RotateCount++
		}
		columns = append(columns, "ip_since", "rotate_count")
	}
	if changedIP || newInstance {
		next.OnlineCount, next.LastCheckAt, next.LastCheckOK, next.LastCheckNote = 0, nil, nil, ""
		columns = append(columns, "online_count", "last_check_at", "last_check_ok", "last_check_note")
	}
	if newInstance {
		next.LightsailStaticIPName, next.LightsailStaticIPARN = "", ""
		columns = append(columns, "lightsail_static_ip_name", "lightsail_static_ip_arn")
	}
	progress := awsOperation{
		JobID: r.Job.ID, Action: "reconnect", Phase: "publish",
		ReconnectFiltered: !changedIP && !newInstance && s.Status == models.ServerFiltered,
	}
	err = o.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ? AND enabled = ? AND updated_at = ?", s.ProviderAccountID, true, s.ProviderAccount.UpdatedAt).
			Select("id").Take(&models.ProviderAccount{}).Error; err != nil {
			return err
		}
		return o.checkpointAWS(tx, &next, &progress, columns...)
	})
	if err != nil {
		return err
	}
	if changedIP && s.IPv4 != "" {
		o.poolRetire(s, s.IPv4, "", false, false, false, "Lightsail public IPv4 changed")
	}
	*s, *op = next, progress
	o.poolUse(s)
	r.PublishServer(s)
	r.Info("Lightsail confirmed %s at %s", inst.Name, inst.IPv4)
	return nil
}
