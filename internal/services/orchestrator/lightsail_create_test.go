package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	"microserver/internal/models"
	"microserver/internal/services/providers"
)

type mockLightsailLaunch struct {
	*mockAWS
	token   string
	creates int
}

func (m *mockLightsailLaunch) Regions(context.Context) ([]providers.Option, error) {
	return []providers.Option{{ID: "us-east-1", Zones: []string{"us-east-1a"}}}, nil
}

func (m *mockLightsailLaunch) LightsailCatalog(context.Context, string) (providers.LightsailCatalog, error) {
	return providers.LightsailCatalog{
		Images: []providers.LightsailImage{{ID: "ubuntu", MinPower: 500}},
		Plans: []providers.LightsailPlan{
			{Option: providers.Option{ID: "nano"}, Power: 298},
			{Option: providers.Option{ID: "small"}, Power: 700},
		},
	}, nil
}

func (m *mockLightsailLaunch) CreateLightsail(_ context.Context, req providers.LightsailCreateRequest) error {
	m.creates++
	if req.Zone != "us-east-1a" || req.Image != "ubuntu" || req.Plan != "small" || req.Token == "" ||
		!strings.Contains(req.UserData, "ssh-ed25519") || !strings.Contains(req.UserData, "NOPASSWD") {
		return errors.New("incorrect Lightsail create request")
	}
	m.token = req.Token
	m.instances[req.Ref] = providers.AWSInstance{Identity: "arn:aws:123:created", Instance: providers.Instance{
		Ref: req.Ref, Name: "created", Region: "us-east-1", Status: "running", IPv4: "198.51.100.40",
	}}
	return errors.New("AWS created the instance but the response was lost")
}

func (m *mockLightsailLaunch) OwnedLightsail(ctx context.Context, ref, token string) (providers.AWSInstance, error) {
	inst, err := m.Inspect(ctx, ref)
	if err == nil && token != m.token {
		return providers.AWSInstance{}, providers.ErrLightsailOwnership
	}
	return inst, err
}

func TestLightsailProvisionValidatesPlanAndResumesWithoutCreatingTwice(t *testing.T) {
	o, cloud, _, _, acc, _ := setupAWS(t, "aws_lightsail")
	launch := &mockLightsailLaunch{mockAWS: cloud}
	o.Provider = func(*models.ProviderAccount) (providers.Provider, error) { return launch, nil }
	remote := &awsSetupRemote{}
	o.Connect = func(_ context.Context, s *models.Server) (Remote, string, error) {
		if s.SSHUser != lightsailSSHUser || !strings.HasPrefix(s.SSHHostKey, "SHA256:") {
			return nil, "", errors.New("managed SSH was not pinned")
		}
		return remote, "ssh-ed25519 HOSTKEY", nil
	}
	ctx := context.Background()
	p := ProvisionParams{Name: "created", Region: "us-east-1", Zone: "us-east-1a", Image: "ubuntu", Plan: "nano"}
	if _, err := o.QueueLightsailProvision(ctx, acc, p, 1, "test"); !errors.Is(err, ErrLightsailSelection) {
		t.Fatalf("incompatible plan: %v", err)
	}
	p.Zone, p.Plan = "us-east-1c", "small"
	if _, err := o.QueueLightsailProvision(ctx, acc, p, 1, "test"); !errors.Is(err, ErrLightsailSelection) {
		t.Fatalf("wrong zone: %v", err)
	}
	p.Zone = "us-east-1a"
	queued, err := o.QueueLightsailProvision(ctx, acc, p, 1, "test")
	if err != nil || len(queued) != 1 || queued[0].ServerID == nil {
		t.Fatalf("queue: %v, %v", queued, err)
	}
	if result := waitJob(t, o, queued[0].ID); result.Status != models.JobFailed || !strings.Contains(result.Error, "response was lost") {
		t.Fatalf("lost create response: %s %s", result.Status, result.Error)
	}
	var s models.Server
	if err := o.DB.First(&s, *queued[0].ServerID).Error; err != nil {
		t.Fatal(err)
	}
	if !s.IsAWS() || s.Status != models.ServerAWSRecovery || s.AWSIdentity != "" {
		t.Fatalf("unexpected server checkpoint: %+v", s)
	}
	job, err := o.QueueAWSPower(&s, "resume", "test")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
		t.Fatal(result.Error)
	}
	if err := o.DB.First(&s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	if s.Status != models.ServerActive || s.AWSIdentity != "arn:aws:123:created" || s.Plan != "small" || s.IPv4 != "198.51.100.40" ||
		launch.creates != 1 || remote.installs != 1 {
		t.Fatalf("provisioned status=%s, identity=%s, plan=%s, IPv4=%s, creates=%d, installs=%d", s.Status, s.AWSIdentity, s.Plan, s.IPv4, launch.creates, remote.installs)
	}
}
