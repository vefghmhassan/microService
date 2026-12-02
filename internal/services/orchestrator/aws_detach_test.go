package orchestrator

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"microserver/internal/models"
	"microserver/internal/services/providers"
)

func TestAWSDetachWorksWithoutAWSOrSSH(t *testing.T) {
	for _, tc := range []struct {
		provider string
		status   string
		identity string
		setup    string
	}{
		{"aws_ec2", models.ServerError, "arn:aws:ec2:test", ""},
		{"aws_lightsail", models.ServerStopped, "arn:aws:lightsail:test", ""},
		{"aws_lightsail", models.ServerAWSRecovery, "", awsDiscoverPanel},
	} {
		t.Run(tc.provider+"/"+tc.status, func(t *testing.T) {
			o, _, _, _, _, _ := setup(t)
			var awsCalls, sshCalls atomic.Int32
			o.Provider = func(*models.ProviderAccount) (providers.Provider, error) {
				awsCalls.Add(1)
				return nil, errors.New("account credentials expired")
			}
			o.Connect = func(context.Context, *models.Server) (Remote, string, error) {
				sshCalls.Add(1)
				return nil, "", errors.New("server is offline")
			}
			dest := &flakyDest{down: true}
			o.Dests = func() []NamedDest { return []NamedDest{{ID: 11, Name: "offline", Destination: dest}} }
			acc := models.ProviderAccount{Name: tc.provider, Type: tc.provider, Enabled: false}
			if err := o.DB.Create(&acc).Error; err != nil {
				t.Fatal(err)
			}
			s := models.Server{
				Name: "offline", ProviderAccountID: acc.ID, ProviderRef: "us-east-1/offline",
				Status: tc.status, AWSIdentity: tc.identity, AWSSetup: tc.setup,
				IPv4: "192.0.2.10", UploadedIP: "192.0.2.10", XUIPort: 2053,
				SSHPrivateKey: "test-key", XUIToken: "test-token", XUIPassword: "test-password",
			}
			other := models.Server{
				Name: "other", ProviderAccountID: acc.ID, ProviderRef: "us-east-1/other",
				Status: models.ServerActive, AWSIdentity: "arn:aws:other", XUIPort: 2053,
			}
			for _, row := range []*models.Server{&s, &other} {
				if err := o.DB.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			job, err := o.QueueAWSDetach(s.ID, "test")
			if err != nil {
				t.Fatal(err)
			}
			if got := waitJob(t, o, job.ID); got.Status != models.JobDone {
				t.Fatalf("detach: %s", got.Error)
			}
			again, err := o.QueueAWSDetach(s.ID, "test")
			if err != nil || again.ID != job.ID {
				t.Fatalf("repeat: %+v, %v", again, err)
			}
			if err := o.DB.First(&s, s.ID).Error; err != nil || s.Status != models.ServerDeleted ||
				s.IsAWS() || s.SSHPrivateKey != "" || s.XUIToken != "" || s.XUIPassword != "" {
				t.Fatalf("detach was not persisted: status=%q AWS binding=%t err=%v", s.Status, s.IsAWS(), err)
			}
			if err := o.DB.First(&acc, acc.ID).Error; err != nil || acc.Enabled {
				t.Fatalf("provider changed: enabled=%t err=%v", acc.Enabled, err)
			}
			if err := o.DB.First(&other, other.ID).Error; err != nil || other.Status != models.ServerActive {
				t.Fatalf("other server changed: status=%q err=%v", other.Status, err)
			}
			var retry models.PanelCleanup
			if err := o.DB.Where("dest_id = ? AND address = ?", 11, s.IPv4).First(&retry).Error; err != nil {
				t.Fatalf("missing destination cleanup retry: %v", err)
			}
			if awsCalls.Load() != 0 || sshCalls.Load() != 0 {
				t.Fatalf("detach called AWS %d times and SSH %d times", awsCalls.Load(), sshCalls.Load())
			}
			syncAll, err := o.Engine.Enqueue(KindSyncAll, nil, map[string]string{"scope": InboundAWS}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if got := waitJob(t, o, syncAll.ID); got.Status != models.JobDone {
				t.Fatal(got.Error)
			}
			var synced []models.Job
			if err := o.DB.Where("kind = ?", KindSync).Find(&synced).Error; err != nil {
				t.Fatal(err)
			}
			if len(synced) != 1 || synced[0].ServerID == nil || *synced[0].ServerID != other.ID {
				t.Fatalf("unexpected sync targets: %+v", synced)
			}
			waitJob(t, o, synced[0].ID)
		})
	}
}

func TestAWSDetachCancelsStuckSyncAndAllowsReattachment(t *testing.T) {
	o, cloud, _, _, acc, s := setupAWS(t, "aws_lightsail")
	started, release := make(chan struct{}), make(chan struct{})
	o.Connect = func(ctx context.Context, _ *models.Server) (Remote, string, error) {
		close(started)
		<-ctx.Done()
		<-release
		return nil, "", ctx.Err()
	}
	syncJob, err := o.Engine.Enqueue(KindSync, &s.ID, struct{}{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("sync did not reach SSH")
	}
	deferredRelease := true
	defer func() {
		if deferredRelease {
			close(release)
		}
	}()
	detach, err := o.QueueAWSDetach(s.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	again, err := o.QueueAWSDetach(s.ID, "test")
	if err != nil || again.ID != detach.ID {
		t.Fatalf("repeat while pending: %+v, %v", again, err)
	}
	if _, err := o.QueueAWSPurge(acc, acc.Name, "test"); !errors.Is(err, ErrAWSDetachPending) {
		t.Fatalf("purge during detach: %v", err)
	}
	close(release)
	deferredRelease = false
	if got := waitJob(t, o, syncJob.ID); got.Status != models.JobCanceled {
		t.Fatalf("stuck sync: %s (%s)", got.Status, got.Error)
	}
	if got := waitJob(t, o, detach.ID); got.Status != models.JobDone {
		t.Fatalf("detach: %s", got.Error)
	}
	// A stale job queued from a sync snapshot must stop before contacting SSH.
	stale, err := o.Engine.Enqueue(KindSync, &s.ID, struct{}{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, o, stale.ID); got.Status != models.JobFailed ||
		got.Error != "AWS server is being removed or is already deleted" {
		t.Fatalf("stale sync: %s (%s)", got.Status, got.Error)
	}
	newAccount := models.ProviderAccount{Name: "new AWS account", Type: acc.Type, Enabled: true}
	if err := o.DB.Create(&newAccount).Error; err != nil {
		t.Fatal(err)
	}
	inst := cloud.instances[s.ProviderRef]
	inst.Status = "stopped"
	cloud.instances[s.ProviderRef] = inst
	reattached := models.Server{ProviderAccountID: newAccount.ID, ProviderRef: s.ProviderRef, AWSIdentity: s.AWSIdentity}
	if _, err := o.AttachAWS(context.Background(), &reattached, "test"); err != nil {
		t.Fatalf("reattach: %v", err)
	}
	purge, err := o.QueueAWSPurge(acc, acc.Name, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, o, purge.ID); got.Status != models.JobDone {
		t.Fatalf("purge after detach: %s", got.Error)
	}
	if len(cloud.operations) != 0 {
		t.Fatalf("account purge touched a detached instance: %v", cloud.operations)
	}
}
