package orchestrator

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/providers"
)

var ErrAWSDetachOnly = errors.New("only an AWS server can be removed from the list")
var ErrAWSDetachPending = errors.New("wait for AWS server removal from the list to finish before deleting the account")
var ErrServerAlreadyDeleted = errors.New("server is already deleted")

func isAWSServer(s *models.Server) bool {
	return s.IsAWS() || (s.ProviderAccount != nil && providers.IsAWS(s.ProviderAccount.Type))
}

// QueueAWSDetach removes one AWS server from management without using AWS.
func (o *Orchestrator) QueueAWSDetach(id uint, source string) (*models.Job, error) {
	o.awsQueueMu.Lock()
	defer o.awsQueueMu.Unlock()

	var s models.Server
	if err := o.DB.Preload("ProviderAccount").First(&s, id).Error; err != nil {
		return nil, err
	}
	if !isAWSServer(&s) {
		return nil, ErrAWSDetachOnly
	}
	statuses := []string{models.JobQueued, models.JobRunning}
	if s.Status == models.ServerDeleted {
		statuses = append(statuses, models.JobDone)
	}
	var job models.Job
	err := o.DB.Where("server_id = ? AND kind = ? AND status IN ?", id, KindAWSDetach, statuses).
		Order("id DESC").First(&job).Error
	if err == nil {
		return &job, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if s.Status == models.ServerDeleted {
		return nil, ErrServerAlreadyDeleted
	}
	pending, err := o.pendingAWSPurge(s.ProviderAccountID)
	if err != nil {
		return nil, err
	}
	if pending != nil {
		return nil, ErrAWSPurgePending
	}

	queued, err := o.Engine.CreateQueued(o.DB, KindAWSDetach, &id, struct{}{}, source)
	if err != nil {
		return nil, err
	}
	o.CancelServerJobs([]uint{id}, KindAWSDetach)
	o.Engine.Dispatch(queued)
	return queued, nil
}

func (o *Orchestrator) awsDetach(ctx context.Context, r *jobs.Run) error {
	if r.Job.ServerID == nil {
		return errors.New("AWS removal requires a server")
	}
	defer o.awsLock(*r.Job.ServerID)()
	var s models.Server
	if err := o.DB.WithContext(ctx).Preload("ProviderAccount").First(&s, *r.Job.ServerID).Error; err != nil {
		return err
	}
	if !isAWSServer(&s) {
		return ErrAWSDetachOnly
	}
	if s.Status == models.ServerDeleted {
		return nil
	}

	r.Step("remove AWS server from the list")
	if err := o.DB.WithContext(ctx).Model(&s).Update("status", models.ServerDeleting).Error; err != nil {
		return err
	}
	r.PublishServer(&s)

	cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	o.retireResources(cleanupCtx, r, &s)

	// Release the identity only once cleanup finishes so an explicit
	// reattachment cannot race with removal of the old panel resources.
	s.Status, s.AWSIdentity, s.AWSSetup, s.AWSOperation = models.ServerDeleted, "", "", ""
	s.SSHPrivateKey, s.XUIToken, s.XUIPassword, s.DeleteAt = "", "", "", nil
	if err := o.DB.WithContext(ctx).Model(&s).
		Select("status", "aws_identity", "aws_setup", "aws_operation", "ssh_private_key", "xui_token", "xui_password", "delete_at").
		Updates(&s).Error; err != nil {
		return err
	}
	r.PublishServer(&s)
	o.QueueSmartSync(false)
	o.QueueNodeSync()
	return nil
}
