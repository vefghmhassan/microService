package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	"microserver/internal/models"
	"microserver/internal/services/providers"
)

func TestLightsailReconnectAfterQuotaWithStaleBackupIP(t *testing.T) {
	o, cloud, dest, s := setupLightsailIPs(t, false, false)
	old := s.IPv4
	inst := cloud.instances[s.ProviderRef]
	inst.IPv4 = "198.51.100.27"
	cloud.instances[s.ProviderRef] = inst
	cloud.failAllocate = errors.Join(providers.ErrLightsailIPRejected, providers.ErrLightsailStaticIPQuota)
	s.SSHUser, s.SSHPrivateKey = "ubuntu", "saved-key"
	if err := o.DB.Model(s).Select("ssh_user", "ssh_private_key").Updates(s).Error; err != nil {
		t.Fatal(err)
	}

	runLightsailJob(t, o, s, "rotate", "panel", models.JobFailed)
	if s.IPv4 != old || len(cloud.operations) != 0 || !strings.Contains(s.LastError, providers.ErrLightsailStaticIPQuota.Error()) {
		t.Fatalf("quota failure changed the instance: %s, %v, %s", s.IPv4, cloud.operations, s.LastError)
	}
	connect, savedPin := o.Connect, s.SSHHostKey
	o.Connect = func(ctx context.Context, candidate *models.Server) (Remote, string, error) {
		if candidate.IPv4 != inst.IPv4 || candidate.SSHUser != "ubuntu" ||
			candidate.SSHPrivateKey != "saved-key" || candidate.SSHHostKey != savedPin {
			return nil, "", errors.New("wrong IP or SSH credentials")
		}
		return connect(ctx, candidate)
	}
	dest.failMove = true
	job, err := o.QueueLightsailReconnect(s.ID, inst.Ref, inst.Identity, "panel")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobFailed || !strings.Contains(result.Error, "destination unavailable") {
		t.Fatalf("publication failure result: %s (%s)", result.Status, result.Error)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	if s.Status != models.ServerAWSRecovery || s.IPv4 != inst.IPv4 || s.UploadedIP != old {
		t.Fatal("publication failure did not preserve the verified address and a resumable state")
	}
	dest.failMove = false
	runLightsailJob(t, o, s, "resume", "panel", models.JobDone)
	if err := o.DB.First(s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	if s.IPv4 != inst.IPv4 || s.UploadedIP != inst.IPv4 || s.Status != models.ServerActive ||
		s.SSHPrivateKey != "saved-key" || s.LastError != "" || len(dest.replaced) != 1 ||
		len(cloud.operations) != 0 || len(cloud.changes) != 1 {
		t.Fatalf("reconnect did not update only the management address: IP=%s, uploaded=%s, status=%s, AWS operations=%v/%v",
			s.IPv4, s.UploadedIP, s.Status, cloud.operations, cloud.changes)
	}
}

func TestLightsailReconnectVerifiesSelectedInstanceBeforeSaving(t *testing.T) {
	o, cloud, _, s := setupLightsailIPs(t, false, false)
	const (
		ref      = "us-east-1/restored"
		identity = "arn:aws:123:restored"
		ip       = "198.51.100.29"
	)
	cloud.instances[ref] = providers.AWSInstance{Identity: identity, Instance: providers.Instance{
		Ref: ref, Name: "restored", Region: s.Region, Status: "running", IPv4: ip,
	}}
	connect := o.Connect
	o.Connect = func(context.Context, *models.Server) (Remote, string, error) {
		return nil, "", errors.New("host key changed")
	}
	job, err := o.QueueLightsailReconnect(s.ID, ref, identity, "panel")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobFailed || !strings.Contains(result.Error, "اثر انگشت") {
		t.Fatalf("host key mismatch result: %s (%s)", result.Status, result.Error)
	}
	var fresh models.Server
	if err := o.DB.First(&fresh, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	if fresh.ProviderRef != s.ProviderRef || fresh.AWSIdentity != s.AWSIdentity || fresh.IPv4 != s.IPv4 ||
		fresh.AWSOperation != s.AWSOperation || fresh.SSHHostKey != s.SSHHostKey {
		t.Fatal("failed verification changed the server binding")
	}

	o.Connect = connect
	job, err = o.QueueLightsailReconnect(s.ID, ref, identity, "panel")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
		t.Fatal(result.Error)
	}
	if err := o.DB.First(&fresh, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	if fresh.ProviderRef != ref || fresh.AWSIdentity != identity || fresh.IPv4 != ip || fresh.SSHPrivateKey != s.SSHPrivateKey {
		t.Fatal("selected Lightsail instance was not saved with the original client key")
	}
}
