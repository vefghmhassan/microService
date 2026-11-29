package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/checker"
	"microserver/internal/services/destination"
	"microserver/internal/services/providers"
	"microserver/internal/services/settings"
	"microserver/internal/services/xui"
)

type mockAWS struct {
	providers.Provider
	instances  map[string]providers.AWSInstance
	next       []string
	operations []string
	failStart  bool
	failPurge  string
}

func (m *mockAWS) Existing(context.Context, string) ([]providers.AWSInstance, error) { return nil, nil }
func (m *mockAWS) Inspect(_ context.Context, ref string) (providers.AWSInstance, error) {
	i, ok := m.instances[ref]
	if !ok {
		return i, providers.ErrNotFound
	}
	return i, nil
}
func (m *mockAWS) Stop(_ context.Context, ref, identity string) error {
	i := m.instances[ref]
	if identity != i.Identity {
		return errors.New("wrong identity")
	}
	m.operations = append(m.operations, "stop")
	i.Status, i.IPv4 = "stopped", ""
	m.instances[ref] = i
	return nil
}
func (m *mockAWS) Start(_ context.Context, ref, identity string) error {
	i := m.instances[ref]
	if identity != i.Identity || i.Status != "stopped" {
		return errors.New("wrong instance or state")
	}
	m.operations = append(m.operations, "start")
	if m.failStart {
		return errors.New("start is blocked")
	}
	i.Status, i.IPv4 = "running", m.next[0]
	m.next = m.next[1:]
	m.instances[ref] = i
	return nil
}
func (m *mockAWS) Purge(_ context.Context, ref, identity string) error {
	if ref == m.failPurge {
		return errors.New("deletion denied")
	}
	if i, ok := m.instances[ref]; !ok || i.Identity != identity {
		return errors.New("wrong identity")
	}
	m.operations = append(m.operations, "purge:"+ref)
	delete(m.instances, ref)
	return nil
}

type awsTestDest struct {
	fakeDest
	active   []string
	failMove bool
}

func (d *awsTestDest) SetActive(_ context.Context, addr string, active bool) error {
	d.active = append(d.active, fmt.Sprintf("%s:%t", addr, active))
	return nil
}
func (d *awsTestDest) ReplaceAddressInactive(ctx context.Context, old, next, country string) (*destination.ReplaceResult, error) {
	if d.failMove {
		return nil, errors.New("destination unavailable")
	}
	return d.fakeDest.ReplaceAddress(ctx, old, next, country)
}

func setupAWS(t *testing.T, typ string) (*Orchestrator, *mockAWS, *fakePanel, *awsTestDest, *models.ProviderAccount, *models.Server) {
	t.Helper()
	o, _, panel, _, _, _ := setup(t)
	dest := &awsTestDest{}
	m := &mockAWS{instances: map[string]providers.AWSInstance{
		"us-east-1/first": {Identity: "arn:aws:123:first", Instance: providers.Instance{
			Ref: "us-east-1/first", Name: "first", Region: "us-east-1", Status: "running", IPv4: "198.51.100.10",
		}},
	}}
	o.Provider = func(*models.ProviderAccount) (providers.Provider, error) { return m, nil }
	o.Dests = func() []NamedDest { return []NamedDest{{ID: 11, Name: "original", Destination: dest}} }
	acc := &models.ProviderAccount{Name: "AWS", Type: typ, Enabled: true}
	if err := o.DB.Create(acc).Error; err != nil {
		t.Fatal(err)
	}
	panel.inbounds = []xui.Inbound{{ID: 7, Port: 443, Enable: true, Up: 100, Down: 200}}
	s := &models.Server{ProviderRef: "us-east-1/first", AWSIdentity: "arn:aws:123:first", ProviderAccountID: acc.ID, XUIPort: 2053}
	if err := o.AttachAWS(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	return o, m, panel, dest, acc, s
}

func TestAWSTrafficRotationResumesPublicationAndResetsLocalCounters(t *testing.T) {
	for _, typ := range []string{"aws_ec2", "aws_lightsail"} {
		t.Run(typ, func(t *testing.T) {
			o, m, panel, dest, _, s := setupAWS(t, typ)
			m.next = []string{"198.51.100.10", "198.51.100.11"}
			dest.failMove = true
			panel.inbounds[0].Up += 800 * gb
			s.TrafficLimitGB = 800
			s.UploadedIP, s.UploadedAt, s.AWSPublications = s.IPv4, timeNow(), `{"11":[false]}`
			if err := o.DB.Model(s).Select("traffic_limit_gb", "uploaded_ip", "uploaded_at", "aws_publications").Updates(s).Error; err != nil {
				t.Fatal(err)
			}
			if err := o.CollectStats(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			if s.TrafficUp != 800*gb || o.Settings.Bool(settings.TrafficAuto) {
				t.Fatalf("traffic or settings: %d", s.TrafficUp)
			}
			o.enforceTrafficCap(s)
			var id uint
			o.DB.Model(&models.Job{}).Where("server_id = ? AND kind = ?", s.ID, KindAWSPower).Pluck("id", &id)
			if id == 0 {
				t.Fatal("no traffic job queued")
			}
			if j := waitJob(t, o, id); j.Status != models.JobFailed {
				t.Fatalf("wanted publication failure: %+v", j)
			}
			if err := o.DB.First(s, s.ID).Error; err != nil {
				t.Fatal(err)
			}
			if s.Status != models.ServerAWSRecovery || s.IPv4 != "198.51.100.11" || s.TrafficUp != 0 || s.TrafficDown != 0 {
				t.Fatalf("failed state: %+v", s)
			}
			if !slices.Equal(m.operations, []string{"stop", "start", "stop", "start"}) {
				t.Fatalf("power calls: %v", m.operations)
			}
			dest.failMove = false
			j, err := o.QueueAWSPower(s, "resume", "test")
			if err != nil {
				t.Fatal(err)
			}
			if j := waitJob(t, o, j.ID); j.Status != models.JobDone {
				t.Fatalf("%+v", j)
			}
			if len(m.operations) != 4 || len(dest.replaced) != 1 || !slices.Equal(dest.active, []string{"198.51.100.10:false", "198.51.100.11:true"}) {
				t.Fatalf("power/destination calls: %v %v %v", m.operations, dest.replaced, dest.active)
			}
			panel.inbounds[0].Up += 12
			panel.inbounds[0].Down += 7
			if err := o.CollectStats(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			if s.TrafficUp != 12 || s.TrafficDown != 7 || s.Status != models.ServerActive || s.ProviderRef != "us-east-1/first" || s.AWSIdentity != "arn:aws:123:first" || s.XUIPort != 2053 {
				t.Fatalf("restored server: %+v", s)
			}
		})
	}
}

func TestAWSManualStopAndResumeOfFailedStart(t *testing.T) {
	o, m, _, _, _, s := setupAWS(t, "aws_ec2")
	j, err := o.QueueAWSPower(s, "stop", "test")
	if err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, o, j.ID); j.Status != models.JobDone {
		t.Fatalf("stop: %+v", j)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil || s.Status != models.ServerStopped {
		t.Fatalf("stopped server: %+v %v", s, err)
	}
	if !slices.Equal(m.operations, []string{"stop"}) {
		t.Fatalf("power calls: %v", m.operations)
	}
	m.failStart = true
	j, err = o.QueueAWSPower(s, "start", "test")
	if err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, o, j.ID); j.Status != models.JobFailed || !strings.Contains(j.Error, "start is blocked") {
		t.Fatalf("start: %+v", j)
	}
	m.failStart = false
	m.next = []string{"198.51.100.12"}
	j, err = o.QueueAWSPower(s, "resume", "test")
	if err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, o, j.ID); j.Status != models.JobDone {
		t.Fatalf("resume: %+v", j)
	}
	if !slices.Equal(m.operations, []string{"stop", "start", "start"}) {
		t.Fatalf("power calls: %v", m.operations)
	}
}

func TestAWSPurgeRequiresAccountConfirmationAndRetainsFailures(t *testing.T) {
	o, m, _, _, acc, s := setupAWS(t, "aws_lightsail")
	other := *s
	other.ID, other.Name, other.ProviderRef, other.AWSIdentity = 0, "second", "us-east-1/second", "arn:aws:123:second"
	if err := o.DB.Omit("ProviderAccount").Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	m.instances[other.ProviderRef] = providers.AWSInstance{Identity: other.AWSIdentity}
	if _, err := o.DeleteServer(s.ID, "test"); !errors.Is(err, ErrAWSDeleteProtected) {
		t.Fatalf("delete: %v", err)
	}
	if _, err := o.QueueReplace(s, "test", "test"); !errors.Is(err, ErrAWSDeleteProtected) {
		t.Fatalf("replace: %v", err)
	}
	if _, err := o.ScheduleDelete(s.ID, 0, "test"); !errors.Is(err, ErrAWSDeleteProtected) {
		t.Fatalf("schedule: %v", err)
	}
	if _, err := o.QueueAWSPurge(acc, "bad name", "test"); err == nil {
		t.Fatal("purge accepted an incorrect name")
	}
	m.failPurge = other.ProviderRef
	j, err := o.QueueAWSPurge(acc, acc.Name, "test")
	if err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, o, j.ID); j.Status != models.JobFailed {
		t.Fatalf("purge: %+v", j)
	}
	if err := o.DB.First(acc, acc.ID).Error; err != nil || acc.Enabled {
		t.Fatalf("account not retained and disabled: %+v %v", acc, err)
	}
	if err := o.DB.First(&other, other.ID).Error; err != nil || other.Status != models.ServerAWSRecovery {
		t.Fatalf("failed instance not retained: %+v %v", other, err)
	}
	m.failPurge = ""
	j, err = o.QueueAWSPurge(acc, acc.Name, "test")
	if err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, o, j.ID); j.Status != models.JobDone {
		t.Fatalf("retry: %+v", j)
	}
	if !slices.Equal(m.operations, []string{"purge:us-east-1/first", "purge:us-east-1/second"}) {
		t.Fatalf("deletions in AWS: %v", m.operations)
	}
}

func TestAWSTemplateIsolatedWithSamePortAndSharedXray(t *testing.T) {
	o, _, _, _, _, _ := setup(t)
	tpl := models.InboundTemplate{Scope: InboundAWS, Family: models.FamilyBoth, Port: 443, Remark: "amazon", Protocol: "vless"}
	if err := o.DB.Create(&tpl).Error; err != nil {
		t.Fatal(err)
	}
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		t.Fatal(err)
	}
	aws := snap.For(&models.Server{AWSIdentity: "test"})
	common := snap.For(&models.Server{})
	if len(aws.Inbounds) != 1 || aws.Inbounds[0].ID != tpl.ID || len(common.Inbounds) != 1 || common.Inbounds[0].ID == tpl.ID ||
		aws.Xray.Outbounds != common.Xray.Outbounds || aws.Xray.Routing != common.Xray.Routing || aws.Hash == common.Hash {
		t.Fatalf("AWS and default scopes: %+v / %+v", aws, common)
	}
}

func TestAWSServiceRestartAfterStopDoesNotStopTwice(t *testing.T) {
	o, cloud, _, _, _, s := setupAWS(t, "aws_ec2")
	cloud.next = []string{"198.51.100.13"}
	if err := cloud.Stop(context.Background(), s.ProviderRef, s.AWSIdentity); err != nil {
		t.Fatal(err)
	}
	job := models.Job{Kind: KindAWSPower, ServerID: &s.ID, Status: models.JobRunning,
		Params: `{"action":"rotate"}`, State: "{}"}
	if err := o.DB.Create(&job).Error; err != nil {
		t.Fatal(err)
	}
	s.Status = models.ServerRotating
	op := awsOperation{JobID: job.ID, Action: "rotate", Phase: "stop", OriginalIP: s.IPv4}
	if err := o.checkpointAWS(o.DB, s, &op, "status"); err != nil {
		t.Fatal(err)
	}
	o.Engine = jobs.NewEngine(o.DB, 1)
	o.Register()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := o.Engine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, o, job.ID); j.Status != models.JobDone {
		t.Fatalf("resume: %+v", j)
	}
	if !slices.Equal(cloud.operations, []string{"stop", "start"}) {
		t.Fatalf("power calls: %v", cloud.operations)
	}
}

func TestAWSFilteredAddressExhaustsAttemptsWithoutReplacement(t *testing.T) {
	o, cloud, _, dest, _, s := setupAWS(t, "aws_lightsail")
	cloud.next = []string{"198.51.100.77"}
	o.Check = func(context.Context, string, int) *checker.Result { return &checker.Result{Verdict: checker.Filtered} }
	if err := o.Settings.Set(map[string]string{settings.RotateMaxAttempts: "1"}); err != nil {
		t.Fatal(err)
	}
	j, err := o.QueueAWSPower(s, "rotate", "test")
	if err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, o, j.ID); j.Status != models.JobFailed || !strings.Contains(j.Error, "after 1 attempts") {
		t.Fatalf("%+v", j)
	}
	if len(dest.replaced) != 0 || !slices.Equal(cloud.operations, []string{"stop", "start"}) {
		t.Fatalf("power/destination calls: %v %v", cloud.operations, dest.replaced)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil || s.Status != models.ServerAWSRecovery || s.IPv4 != "198.51.100.10" {
		t.Fatalf("server: %+v, %v", s, err)
	}
}

func TestAWSAttachRejectsDuplicateAcrossAccounts(t *testing.T) {
	o, _, _, _, acc, s := setupAWS(t, "aws_ec2")
	other := &models.ProviderAccount{Name: "second account", Type: acc.Type, Enabled: true}
	if err := o.DB.Create(other).Error; err != nil {
		t.Fatal(err)
	}
	candidate := &models.Server{ProviderRef: s.ProviderRef, AWSIdentity: s.AWSIdentity, ProviderAccountID: other.ID, XUIPort: 2053}
	if err := o.AttachAWS(context.Background(), candidate); !errors.Is(err, ErrAWSRegistered) {
		t.Fatalf("attach twice: %v", err)
	}
}

func TestAWSTrafficCounterRestartsAndInboundReplacement(t *testing.T) {
	prev := models.InboundStat{ID: 1, AWSInboundID: 4, RawUp: 100, RawDown: 200}
	up, down := awsCounterDelta(prev, xui.Inbound{ID: 4, Up: 10, Down: 240})
	if up != 10 || down != 40 {
		t.Fatalf("reset deltas: %d %d", up, down)
	}
	up, down = awsCounterDelta(prev, xui.Inbound{ID: 5, Up: 150, Down: 250})
	if up != 150 || down != 250 {
		t.Fatalf("new inbound deltas: %d %d", up, down)
	}
}
