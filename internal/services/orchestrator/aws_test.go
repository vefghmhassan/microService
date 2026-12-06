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
	"microserver/internal/services/linkgen"
	"microserver/internal/services/providers"
	"microserver/internal/services/secret"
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
	hostKeyErr error
}

func (m *mockAWS) Existing(context.Context, string) ([]providers.AWSInstance, error) { return nil, nil }
func (m *mockAWS) HostFingerprints(context.Context, string) ([]string, error) {
	if m.hostKeyErr != nil {
		return nil, m.hostKeyErr
	}
	return []string{"SHA256:kpEa+rw/Uq3zxaYZN8KT501iBtJOIdHG52dFi66EEfQ"}, nil
}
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

func (d *awsTestDest) ApplyAWSConfigs(_ context.Context, in destination.AWSConfigsRequest) (map[string]uint, error) {
	ids := make(map[string]uint, len(in.Configs))
	var urls []string
	for i, config := range in.Configs {
		ids[config.Key] = uint(i + 1)
		u, err := linkgen.WithDisplayName(config.Link, config.Name)
		if err != nil {
			return nil, err
		}
		urls = append(urls, u)
	}
	if in.Create && !in.Preview {
		d.uploads = append(d.uploads, urls)
	}
	return ids, nil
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
	job, err := o.AttachAWS(context.Background(), s, "test")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
		t.Fatal(result.Error)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil {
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
	if _, err := o.AttachAWS(context.Background(), candidate, "test"); !errors.Is(err, ErrAWSRegistered) {
		t.Fatalf("attach twice: %v", err)
	}
}

type awsSetupRemote struct {
	fakeRemote
	present  bool
	installs int
	legacy   bool
}

func (r *awsSetupRemote) Run(ctx context.Context, cmd string, logLine func(string)) (string, error) {
	switch {
	case strings.Contains(cmd, "command -v x-ui"):
		if r.present {
			return "present\n", nil
		}
		return "absent\n", nil
	case strings.Contains(cmd, "XUI_NONINTERACTIVE=1"):
		r.installs++
		r.present = true
		if logLine != nil {
			logLine("test-install-token-must-not-be-logged")
		}
		return "test-install-token-must-not-be-logged", nil
	case strings.Contains(cmd, "setting -show"):
		return "Panel is secure with SSL\nport: 2053\nwebBasePath: /existing/\n", nil
	case strings.Contains(cmd, "-tokenName microserver-"):
		if r.legacy {
			return "", errors.New("flag provided but not defined")
		}
		return "apiToken: mock-dedicated-token\n", nil
	default:
		return r.fakeRemote.Run(ctx, cmd, logLine)
	}
}

func (r *awsSetupRemote) ReadFile(ctx context.Context, path string) (string, error) {
	if !r.present {
		return "", errors.New("not installed")
	}
	return r.fakeRemote.ReadFile(ctx, path)
}

func awsCandidate(cloud *mockAWS, acc *models.ProviderAccount, status string) *models.Server {
	s := &models.Server{ProviderAccountID: acc.ID, ProviderRef: "us-east-1/second", AWSIdentity: "arn:aws:123:second"}
	cloud.instances[s.ProviderRef] = providers.AWSInstance{Identity: s.AWSIdentity, Instance: providers.Instance{
		Ref: s.ProviderRef, Name: "second", Region: "us-east-1", Status: status, IPv4: "198.51.100.40",
	}}
	return s
}

func TestAWSFirstStartInstallsAndResumesTemplateWithoutReinstall(t *testing.T) {
	o, cloud, panel, _, acc, _ := setupAWS(t, "aws_ec2")
	remote := &awsSetupRemote{}
	o.Connect = func(context.Context, *models.Server) (Remote, string, error) {
		return remote, "ssh-ed25519 HOSTKEY", nil
	}
	s := awsCandidate(cloud, acc, "stopped")
	cloud.next = []string{"198.51.100.41"}
	template := models.InboundTemplate{Remark: "AWS", Scope: InboundAWS, Family: models.FamilyBoth, Port: 443,
		Protocol: "vless", Enabled: true, Settings: `{"clients":[{"id":"test-id","email":"demo"}]}`, StreamSettings: `{"network":"tcp","security":"none"}`}
	if err := o.DB.Create(&template).Error; err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	job, err := o.AttachAWS(ctx, s, "test")
	if err != nil || job != nil || s.Status != models.ServerStopped || remote.installs != 0 {
		t.Fatalf("stopped attachment: state=%s job=%v error=%v installs=%d", s.Status, job, err, remote.installs)
	}
	job, err = o.QueueAWSPower(s, "start", "test")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an unrelated inbound occupying the template's port on first boot.
	if result := waitJob(t, o, job.ID); result.Status != models.JobFailed || !strings.Contains(result.Error, "unmanaged inbound") {
		t.Fatalf("first start: %s %s", result.Status, result.Error)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil || s.Status != models.ServerAWSRecovery || s.AWSSetup != awsApplyTemplate || s.XUIPort != 31000 {
		t.Fatalf("recovery checkpoint: %s %s %d, %v", s.Status, s.AWSSetup, s.XUIPort, err)
	}
	var leaked int64
	o.DB.Model(&models.JobLog{}).Where("job_id = ? AND message LIKE ?", job.ID, "%test-install-token-must-not-be-logged%").Count(&leaked)
	if leaked != 0 {
		t.Fatal("installer output exposed a generated token")
	}
	panel.inbounds = nil
	job, err = o.QueueAWSPower(s, "resume", "test")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
		t.Fatal(result.Error)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil || s.Status != models.ServerActive || s.AWSSetup != "" || s.AppliedHash == "" {
		t.Fatalf("finished setup: %s %s %q, %v", s.Status, s.AWSSetup, s.AppliedHash, err)
	}
	if remote.installs != 1 || !slices.Equal(cloud.operations, []string{"start"}) || len(panel.inbounds) != 1 || panel.inbounds[0].Remark != "[ms] AWS" {
		t.Fatalf("unexpected setup side effects: installs=%d operations=%v inbounds=%d", remote.installs, cloud.operations, len(panel.inbounds))
	}
}

func TestAWSAttachAdoptsPreinstalledPanel(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			o, cloud, panel, _, acc, _ := setupAWS(t, "aws_ec2")
			remote := &awsSetupRemote{present: true, legacy: legacy}
			o.Connect = func(context.Context, *models.Server) (Remote, string, error) {
				return remote, "ssh-ed25519 HOSTKEY", nil
			}
			s := awsCandidate(cloud, acc, "running")
			job, err := o.AttachAWS(context.Background(), s, "test")
			if err != nil {
				t.Fatal(err)
			}
			if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
				t.Fatal(result.Error)
			}
			if err := o.DB.First(s, s.ID).Error; err != nil {
				t.Fatal(err)
			}
			wantToken := secret.String("mock-dedicated-token")
			if legacy {
				wantToken = "tok-admin"
			}
			if s.Status != models.ServerActive || s.XUIPort != 2053 || s.XUIScheme != "https" || s.XUIBasePath != "existing" || s.XUIToken != wantToken {
				t.Fatalf("adopted panel: %s %d %s %s, dedicated token=%t", s.Status, s.XUIPort, s.XUIScheme, s.XUIBasePath, s.XUIToken == wantToken)
			}
			if remote.installs != 0 || len(panel.inbounds) != 1 || panel.inbounds[0].ID != 7 || s.AppliedHash != "" {
				t.Fatal("existing panel was modified")
			}
		})
	}
}

func TestAWSAttachRequiresVerifiedHostFingerprint(t *testing.T) {
	o, cloud, _, _, acc, _ := setupAWS(t, "aws_ec2")
	cloud.hostKeyErr = errors.New("GetConsoleOutput not authorized")
	s := awsCandidate(cloud, acc, "running")
	s.XUIPort = 2053
	if _, err := o.AttachAWS(context.Background(), s, "test"); !errors.Is(err, ErrAWSHostFingerprint) || s.ID != 0 {
		t.Fatalf("attachment without a verifiable host key: id=%d error=%v", s.ID, err)
	}
	s.SSHHostKey = "SHA256:kpEa+rw/Uq3zxaYZN8KT501iBtJOIdHG52dFi66EEfQ"
	o.Connect = func(context.Context, *models.Server) (Remote, string, error) {
		return nil, "", errors.New("host key changed")
	}
	job, err := o.AttachAWS(context.Background(), s, "test")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobFailed || !strings.Contains(result.Error, "مطابقت ندارد") {
		t.Fatalf("host key mismatch: %s %s", result.Status, result.Error)
	}
}

func TestAWSCredentialsReplaceOnlyAfterSSHAuthentication(t *testing.T) {
	o, _, _, _, _, s := setupAWS(t, "aws_ec2")
	try := &models.Server{SSHUser: "ubuntu", SSHPrivateKey: "new-test-key"}
	o.Connect = func(context.Context, *models.Server) (Remote, string, error) {
		return nil, "", errors.New("unable to authenticate")
	}
	if err := o.UpdateAWSSSH(context.Background(), s.ID, try); err == nil {
		t.Fatal("rejected SSH key was saved")
	}
	if err := o.DB.First(s, s.ID).Error; err != nil || s.SSHPrivateKey != "" {
		t.Fatal("failed update changed the saved key")
	}
	o.Connect = func(_ context.Context, candidate *models.Server) (Remote, string, error) {
		if candidate.SSHPrivateKey != try.SSHPrivateKey || candidate.SSHHostKey != "ssh-ed25519 HOSTKEY" {
			t.Fatal("wrong login key or host pin used")
		}
		return &fakeRemote{}, candidate.SSHHostKey, nil
	}
	if err := o.UpdateAWSSSH(context.Background(), s.ID, try); err != nil {
		t.Fatal(err)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil || s.SSHPrivateKey != try.SSHPrivateKey || s.SSHUser != "ubuntu" {
		t.Fatal("verified SSH key was not saved")
	}
	var stored string
	o.DB.Raw("SELECT ssh_private_key FROM servers WHERE id = ?", s.ID).Scan(&stored)
	if stored == "" || strings.Contains(stored, string(try.SSHPrivateKey)) {
		t.Fatal("SSH key is not encrypted at rest")
	}
}

func TestAWSLinksUseLiveClientsWithTemplateUploadDisabled(t *testing.T) {
	o, _, panel, _, _, s := setupAWS(t, "aws_ec2")
	if err := o.DB.Create(&models.InboundTemplate{Remark: "AWS", Scope: InboundAWS, Port: 443, Protocol: "vless", Enabled: true, Upload: false,
		Settings: `{"clients":[{"id":"template-client","email":"template"}]}`, StreamSettings: `{"security":"none"}`}).Error; err != nil {
		t.Fatal(err)
	}
	private, public, err := linkgen.X25519()
	if err != nil {
		t.Fatal(err)
	}
	panel.inbounds = []xui.Inbound{{ID: 7, Port: 443, Remark: "[ms] AWS", Protocol: "vless", Enable: true,
		Settings:       `{"clients":[{"id":"real-one","email":"one"},{"id":"real-two","email":"two"},{"id":"disabled-id","email":"off","enable":false},{"email":"broken"}]}`,
		StreamSettings: xui.JSONText(fmt.Sprintf(`{"network":"tcp","security":"reality","realitySettings":{"privateKey":%q,"serverNames":["example.org"],"shortIds":["aabb"]}}`, private)),
	}}
	links, _, warning, err := o.AWSConfigLinks(context.Background(), s)
	if err != nil || warning == nil || len(links) != 2 {
		t.Fatalf("links=%d warning=%v error=%v", len(links), warning, err)
	}
	for _, link := range links {
		if !strings.Contains(link.URL, "pbk="+public) || !strings.Contains(link.URL, "real-"+link.Email+"@") || strings.Contains(link.URL, private) {
			t.Fatal("link did not use the live client and public Reality key")
		}
	}
	results, err := o.TestAWSConfigs(context.Background(), s)
	if err != nil || len(results) != 2 || !results[0].OK || !results[1].OK {
		t.Fatalf("manual config tests: %+v, %v", results, err)
	}
}

func TestAWSFirstUploadUsesOnlyOptedInLiveInbounds(t *testing.T) {
	o, cloud, panel, dest, acc, original := setupAWS(t, "aws_ec2")
	if err := o.DB.Model(original).Update("status", models.ServerStopped).Error; err != nil {
		t.Fatal(err)
	}
	entry := models.InboundTemplate{Remark: "aws", Scope: InboundAWS, Family: models.FamilyBoth, Port: 443, Protocol: "vless", Enabled: true, Upload: true,
		Settings: `{"clients":[{"id":"template-id","email":"template"}]}`, StreamSettings: `{"network":"tcp","security":"none"}`}
	if err := o.DB.Create(&entry).Error; err != nil {
		t.Fatal(err)
	}
	panel.inbounds = []xui.Inbound{
		{ID: 7, Port: 443, Remark: "aws", Protocol: "vless", Enable: true,
			Settings: `{"clients":[{"id":"real-one","email":"one"},{"id":"real-two","email":"two"},{"id":"disabled","enable":false}]}`, StreamSettings: `{"network":"tcp","security":"none"}`},
		{ID: 8, Port: 8443, Remark: "private", Protocol: "vless", Enable: true,
			Settings: `{"clients":[{"id":"private-id","email":"other"}]}`, StreamSettings: `{"network":"tcp","security":"none"}`},
	}
	s := awsCandidate(cloud, acc, "running")
	s.XUIPort = 2053
	job, err := o.AttachAWS(context.Background(), s, "test")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
		t.Fatal(result.Error)
	}
	var first models.Job
	if err := o.DB.Where("kind = ? AND server_id = ?", KindUpload, s.ID).First(&first).Error; err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, first.ID); result.Status != models.JobDone {
		t.Fatal(result.Error)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil || s.AppliedHash != "" || s.UploadedAt == nil || !splitIDs(s.UploadedInbounds)[entry.ID] {
		t.Fatalf("completed activation and upload: applied=%q uploaded=%t tracked=%q err=%v", s.AppliedHash, s.UploadedAt != nil, s.UploadedInbounds, err)
	}
	if len(dest.uploads) != 1 || len(dest.uploads[0]) != 2 || !strings.Contains(dest.uploads[0][0], "real-one@") || !strings.Contains(dest.uploads[0][1], "real-two@") {
		t.Fatal("automatic upload did not select the two opted-in live clients")
	}
	job, err = o.Engine.Enqueue(KindAWSPublishAll, nil, struct{}{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
		t.Fatal(result.Error)
	}
	var uploads int64
	if err := o.DB.Model(&models.Job{}).Where("kind = ? AND server_id = ?", KindUpload, s.ID).Count(&uploads).Error; err != nil || uploads != 1 {
		t.Fatalf("automatic upload was queued again: jobs=%d err=%v", uploads, err)
	}
}

func TestAWSPublicationPolicyQueuesExistingEligibleServer(t *testing.T) {
	o, _, panel, dest, _, s := setupAWS(t, "aws_ec2")
	entry := models.InboundTemplate{Remark: "aws", Scope: InboundAWS, Family: models.FamilyBoth, Port: 443, Protocol: "vless", Enabled: true}
	if err := o.DB.Create(&entry).Error; err != nil {
		t.Fatal(err)
	}
	panel.inbounds = []xui.Inbound{{ID: 7, Port: 443, Remark: "[ms] aws", Protocol: "vless", Enable: true,
		Settings: `{"clients":[{"id":"live-id","email":"live"}]}`, StreamSettings: `{"network":"tcp","security":"none"}`}}
	check := func() {
		t.Helper()
		job, err := o.Engine.Enqueue(KindAWSPublishAll, nil, struct{}{}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
			t.Fatal(result.Error)
		}
	}
	check()
	if len(dest.uploads) != 0 {
		t.Fatal("published with the inbound upload flag off")
	}
	if err := o.DB.Model(&entry).Update("upload", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := o.Settings.Set(map[string]string{settings.VPNPanelAuto: "false"}); err != nil {
		t.Fatal(err)
	}
	check()
	if len(dest.uploads) != 0 {
		t.Fatal("published with automatic uploads off")
	}
	if err := o.Settings.Set(map[string]string{settings.VPNPanelAuto: "true"}); err != nil {
		t.Fatal(err)
	}
	check()
	var job models.Job
	if err := o.DB.Where("kind = ? AND server_id = ?", KindUpload, s.ID).First(&job).Error; err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
		t.Fatal(result.Error)
	}
	if len(dest.uploads) != 1 || len(dest.uploads[0]) != 1 || !strings.Contains(dest.uploads[0][0], "live-id@") || len(panel.inbounds) != 1 || panel.inbounds[0].ID != 7 {
		t.Fatal("existing AWS publication did not preserve and use the live inbound")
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
