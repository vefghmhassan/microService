package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/connectionquality"
	"microserver/internal/services/providers"
)

// PurgeParams names the provider account a purge removes.
var ErrAWSDeleteProtected = errors.New("AWS instances can only be deleted when removing their provider account")
var ErrAWSPurgePending = errors.New("AWS account deletion is in progress")

func (o *Orchestrator) pendingAWSPurge(id uint) (*models.Job, error) {
	var j models.Job
	err := o.DB.Where("kind = ? AND status IN ? AND json_extract(params, '$.account_id') = ?",
		KindPurgeProvider, []string{models.JobQueued, models.JobRunning}, id).First(&j).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &j, err
}

func (o *Orchestrator) UpdateAWSAccount(acc *models.ProviderAccount) error {
	o.awsQueueMu.Lock()
	defer o.awsQueueMu.Unlock()
	pending, err := o.pendingAWSPurge(acc.ID)
	if err != nil {
		return err
	}
	if pending != nil {
		return ErrAWSPurgePending
	}
	res := o.DB.Model(acc).Select("name", "credentials", "country", "enabled", "lightsail_static_ip_rotation").Updates(acc)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

type PurgeParams struct {
	AccountID    uint `json:"account_id"`
	AWSConfirmed bool `json:"aws_confirmed,omitempty"`
}

func (o *Orchestrator) QueueAWSPurge(acc *models.ProviderAccount, confirmation, source string) (*models.Job, error) {
	o.awsQueueMu.Lock()
	defer o.awsQueueMu.Unlock()
	if err := o.DB.First(acc, acc.ID).Error; err != nil {
		return nil, err
	}
	if !providers.IsAWS(acc.Type) || confirmation == "" || confirmation != acc.Name {
		return nil, errors.New("type the exact AWS account name to confirm deleting its attached instances")
	}
	pending, err := o.pendingAWSPurge(acc.ID)
	if err != nil {
		return nil, err
	}
	if pending != nil {
		return pending, nil
	}
	var detaching int64
	if err := o.DB.Model(&models.Job{}).Joins("JOIN servers ON servers.id = jobs.server_id").
		Where("servers.provider_account_id = ? AND jobs.kind = ? AND jobs.status IN ?", acc.ID,
			KindAWSDetach, []string{models.JobQueued, models.JobRunning}).Count(&detaching).Error; err != nil {
		return nil, err
	}
	if detaching > 0 {
		return nil, ErrAWSDetachPending
	}
	if acc.Type == "aws_lightsail" {
		var creating int64
		if err := o.DB.Model(&models.Job{}).Joins("JOIN servers ON servers.id = jobs.server_id").
			Where("servers.provider_account_id = ? AND servers.aws_identity = '' AND servers.aws_setup <> '' AND jobs.kind = ? AND jobs.status IN ?",
				acc.ID, KindAWSPower, []string{models.JobQueued, models.JobRunning}).Count(&creating).Error; err != nil {
			return nil, err
		}
		if creating > 0 {
			return nil, errors.New("wait for Lightsail creation to finish before deleting the account")
		}
	}
	wasEnabled := acc.Enabled
	if err := o.DB.Model(acc).Update("enabled", false).Error; err != nil {
		return nil, err
	}
	j, err := o.Engine.Enqueue(KindPurgeProvider, nil, PurgeParams{AccountID: acc.ID, AWSConfirmed: true}, source)
	if err != nil && wasEnabled {
		_ = o.DB.Model(acc).Update("enabled", true).Error
	}
	return j, err
}

func (o *Orchestrator) protectedAWS(s *models.Server) error {
	if isAWSServer(s) {
		return ErrAWSDeleteProtected
	}
	return nil
}

func (o *Orchestrator) validateDeleteServer(id uint) error {
	var s models.Server
	if err := o.DB.Preload("ProviderAccount").First(&s, id).Error; err != nil {
		return err
	}
	return o.protectedAWS(&s)
}

// CancelServerJobs cancels the queued and running jobs of the given servers,
// except those of kind keep.
func (o *Orchestrator) CancelServerJobs(serverIDs []uint, keep string) {
	if len(serverIDs) == 0 {
		return
	}
	var active []models.Job
	o.DB.Where("server_id IN ? AND status IN ? AND kind <> ?", serverIDs, []string{models.JobQueued, models.JobRunning}, keep).Find(&active)
	for _, j := range active {
		_ = o.Engine.Cancel(j.ID)
	}
}

// DeleteServer queues the deletion of a server. Whatever else is queued or
// running on it is canceled first, so a job stuck on a server that is already
// gone (deleted in the provider's console) cannot hold the deletion back, and
// asking twice does not queue it twice.
func (o *Orchestrator) DeleteServer(serverID uint, source string) (*models.Job, error) {
	if err := o.validateDeleteServer(serverID); err != nil {
		return nil, err
	}
	o.CancelServerJobs([]uint{serverID}, KindDelete)
	var pending []models.Job
	o.DB.Where("server_id = ? AND kind = ? AND status IN ?", serverID, KindDelete, []string{models.JobQueued, models.JobRunning}).
		Order("id").Limit(1).Find(&pending)
	if len(pending) > 0 {
		return &pending[0], nil
	}
	return o.Engine.Enqueue(KindDelete, &serverID, struct{}{}, source)
}

// ScheduleDelete takes the server's configs out of vpn-pannel now and marks
// it for full deletion after the given delay (see RunDueDeletes). The time is
// stored on the row, so a restart does not lose it.
func (o *Orchestrator) ScheduleDelete(serverID uint, after time.Duration, source string) (*models.Job, error) {
	var s models.Server
	if err := o.DB.Preload("ProviderAccount").First(&s, serverID).Error; err != nil {
		return nil, err
	}
	if s.SSHAttached {
		return nil, ErrSSHProviderOperation
	}
	if err := o.protectedAWS(&s); err != nil {
		return nil, err
	}
	at := time.Now().Add(after)
	if err := o.DB.Model(&models.Server{}).Where("id = ?", serverID).Update("delete_at", at).Error; err != nil {
		return nil, err
	}
	o.publishServer(serverID)
	j, err := o.Engine.Enqueue(KindUnpublish, &serverID, struct{}{}, source)
	if err != nil {
		o.DB.Model(&models.Server{}).Where("id = ?", serverID).Update("delete_at", nil)
		o.publishServer(serverID)
		return nil, err
	}
	return j, nil
}

// CancelScheduledDelete drops a scheduled deletion. The configs already
// removed from vpn-pannel stay removed.
func (o *Orchestrator) CancelScheduledDelete(serverID uint) error {
	if err := o.DB.Model(&models.Server{}).Where("id = ?", serverID).Update("delete_at", nil).Error; err != nil {
		return err
	}
	o.publishServer(serverID)
	return nil
}

// RunDueDeletes queues the deletion of every server whose scheduled time
// has come.
func (o *Orchestrator) RunDueDeletes() {
	var due []models.Server
	o.DB.Where("delete_at IS NOT NULL AND delete_at <= ? AND status NOT IN ?", time.Now(),
		[]string{models.ServerDeleting, models.ServerDeleted}).Find(&due)
	for _, s := range due {
		o.DB.Model(&models.Server{}).Where("id = ?", s.ID).Update("delete_at", nil)
		if _, err := o.DeleteServer(s.ID, "schedule"); err != nil {
			continue
		}
	}
}

func (o *Orchestrator) publishServer(id uint) {
	var s models.Server
	if o.DB.First(&s, id).Error == nil && o.Engine != nil && o.Engine.Broker != nil {
		o.Engine.Broker.Publish(serverEvent(&s))
	}
}

// purgeProvider removes a provider account and everything built with it:
// each server is deleted at the provider when its API still answers, its DNS
// record and vpn-pannel configs are removed, and then the rows go. The API is
// usually why the account is being deleted (a dead token), so provider errors
// are only logged.
func (o *Orchestrator) purgeProvider(ctx context.Context, r *jobs.Run) error {
	var p PurgeParams
	if err := r.Params(&p); err != nil || p.AccountID == 0 {
		return errors.New("no provider account given")
	}
	var acc models.ProviderAccount
	if err := o.DB.First(&acc, p.AccountID).Error; err != nil {
		return fmt.Errorf("provider account %d: %w", p.AccountID, err)
	}
	awsAccount := providers.IsAWS(acc.Type)
	if awsAccount && (!p.AWSConfirmed || acc.Enabled) {
		return ErrAWSDeleteProtected
	}
	r.Step("purge " + acc.Name)

	var servers []models.Server
	if err := o.DB.Where("provider_account_id = ?", acc.ID).Order("id").Find(&servers).Error; err != nil {
		return err
	}
	ids := make([]uint, 0, len(servers))
	for i := range servers {
		ids = append(ids, servers[i].ID)
	}
	// Nothing else may keep working on these servers.
	o.CancelServerJobs(ids, "")

	var awsLife providers.AWSLifecycle
	var prov providers.Provider
	var perr error
	if awsAccount {
		awsLife, perr = o.awsClient(&acc)
		if perr != nil {
			return perr
		}
	} else {
		prov, perr = o.Provider(&acc)
	}
	var awsErrors []error
	if perr != nil {
		r.Logf("warn", "provider client: %v (servers are only removed here)", perr)
	}
	live := 0
	for i := range servers {
		s := &servers[i]
		if s.Status == models.ServerDeleted {
			continue
		}
		live++
		s.ProviderAccount = &acc
		if awsAccount {
			if err := o.purgeAWSInstance(ctx, r, s, awsLife); err != nil {
				r.Logf("warn", "%s: %v", s.Name, err)
				awsErrors = append(awsErrors, fmt.Errorf("%s: %w", s.Name, err))
			}
			continue
		}
		if prov != nil && s.ProviderRef != "" {
			dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := prov.Delete(dctx, s.ProviderRef)
			cancel()
			if err != nil && !errors.Is(err, providers.ErrNotFound) {
				r.Logf("warn", "%s: provider delete failed: %v", s.Name, err)
			} else {
				r.Info("%s: deleted at the provider", s.Name)
			}
		}
		o.retire(ctx, r, s, true)
	}

	if len(awsErrors) != 0 {
		o.QueueSmartSync(false)
		o.QueueNodeSync()
		return errors.Join(awsErrors...)
	}
	err := o.DB.Transaction(func(tx *gorm.DB) error {
		if len(ids) > 0 {
			for _, id := range ids {
				if err := connectionquality.PurgeServer(tx, id); err != nil {
					return err
				}
			}
			for _, m := range []any{&models.InboundStat{}, &models.ClientIP{}} {
				if err := tx.Where("server_id IN ?", ids).Delete(m).Error; err != nil {
					return err
				}
			}
			for _, m := range []any{&models.Job{}, &models.CheckRun{}} {
				if err := tx.Model(m).Where("server_id IN ?", ids).Update("server_id", nil).Error; err != nil {
					return err
				}
			}
		}
		if err := tx.Where("provider_account_id = ?", acc.ID).Delete(&models.IPAddress{}).Error; err != nil {
			return err
		}
		if err := tx.Where("provider_account_id = ?", acc.ID).Delete(&models.Location{}).Error; err != nil {
			return err
		}
		if err := tx.Where("provider_account_id = ?", acc.ID).Delete(&models.Server{}).Error; err != nil {
			return err
		}
		return tx.Delete(&acc).Error
	})
	if err != nil {
		return fmt.Errorf("remove rows: %w", err)
	}
	r.Info("account %s and %d servers removed", acc.Name, live)
	o.notify("🗑 حساب %s و %d سرور آن حذف شد", acc.Name, live)
	return nil
}

func (o *Orchestrator) purgeAWSInstance(ctx context.Context, r *jobs.Run, s *models.Server, life providers.AWSLifecycle) error {
	unlock := o.awsLock(s.ID)
	defer unlock()
	if err := o.DB.Preload("ProviderAccount").First(s, s.ID).Error; err != nil {
		return err
	}
	if !s.IsAWS() || s.ProviderRef == "" {
		return ErrAWSDeleteProtected
	}
	identity := s.AWSIdentity
	if identity == "" {
		var op awsOperation
		if err := json.Unmarshal([]byte(s.AWSOperation), &op); err != nil || op.Provision == nil || op.Provision.Token == "" {
			return ErrAWSDeleteProtected
		}
		launch, err := o.lightsailProvisioner(s.ProviderAccount)
		if err != nil {
			return err
		}
		inst, err := launch.OwnedLightsail(ctx, s.ProviderRef, op.Provision.Token)
		switch {
		case errors.Is(err, providers.ErrNotFound), errors.Is(err, providers.ErrLightsailOwnership):
		case err != nil:
			return err
		default:
			identity = inst.Identity
		}
	}
	if err := o.DB.Model(s).Update("status", models.ServerDeleting).Error; err != nil {
		return err
	}
	var err error
	if identity != "" {
		terminateCtx, cancel := context.WithTimeout(ctx, 6*time.Minute)
		err = life.Purge(terminateCtx, s.ProviderRef, identity)
		cancel()
	}
	if err != nil && !errors.Is(err, providers.ErrNotFound) {
		s.Status, s.LastError = models.ServerAWSRecovery, truncate(err.Error(), 500)
		updateErr := o.DB.Model(s).Select("status", "last_error").Updates(s).Error
		r.PublishServer(s)
		return errors.Join(err, updateErr)
	}
	if identity == "" {
		r.Info("%s: no matching instance to remove from AWS", s.ProviderRef)
	} else {
		r.Info("%s: confirmed removed from AWS", s.ProviderRef)
	}
	o.retire(ctx, r, s, true)
	return o.DB.Model(s).Update("status", models.ServerDeleted).Error
}
