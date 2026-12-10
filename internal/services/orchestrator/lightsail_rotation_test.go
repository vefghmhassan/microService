package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"microserver/internal/models"
	"microserver/internal/services/checker"
	"microserver/internal/services/providers"
	"microserver/internal/services/settings"
)

type mockLightsailIPs struct {
	*mockAWS
	ips          map[string]providers.LightsailStaticIP
	changes      []providers.LightsailIPAction
	failAllocate error
	failAttach   error
	loseAllocate bool
	instanceView func(providers.AWSInstance) providers.AWSInstance
}

func (m *mockLightsailIPs) Inspect(ctx context.Context, ref string) (providers.AWSInstance, error) {
	inst, err := m.mockAWS.Inspect(ctx, ref)
	if err == nil && m.instanceView != nil {
		inst = m.instanceView(inst)
	}
	return inst, err
}

func (m *mockLightsailIPs) AttachedStaticIP(_ context.Context, ref, _ string) (providers.LightsailStaticIP, error) {
	_, name, _ := strings.Cut(ref, "/")
	for _, ip := range m.ips {
		if ip.AttachedTo == name {
			return ip, nil
		}
	}
	return providers.LightsailStaticIP{}, providers.ErrNotFound
}

func (m *mockLightsailIPs) GetStaticIP(_ context.Context, _, _, name string) (providers.LightsailStaticIP, error) {
	ip, ok := m.ips[name]
	if !ok {
		return ip, providers.ErrNotFound
	}
	return ip, nil
}

func (m *mockLightsailIPs) StaticIPOperation(context.Context, string, string, string) (bool, error) {
	return true, nil
}

func (m *mockLightsailIPs) ChangeStaticIP(_ context.Context, ref, identity string, action providers.LightsailIPAction, ip providers.LightsailStaticIP) ([]string, error) {
	inst := m.instances[ref]
	if inst.Status != "running" || inst.Identity != identity {
		return nil, errors.New("wrong Lightsail instance or state")
	}
	m.changes = append(m.changes, action)
	_, name, _ := strings.Cut(ref, "/")
	switch action {
	case providers.LightsailAllocateIP:
		if m.failAllocate != nil {
			return nil, m.failAllocate
		}
		if _, ok := m.ips[ip.Name]; ok {
			return nil, errors.New("unexpected duplicate allocation")
		}
		ip.ARN, ip.Address = "arn:new:"+ip.Name, fmt.Sprintf("198.51.100.%d", 10+len(m.changes))
		m.ips[ip.Name] = ip
		if m.loseAllocate {
			m.loseAllocate = false
			return nil, errors.New("connection dropped after Lightsail accepted the allocation")
		}
	case providers.LightsailAttachIP:
		if m.failAttach != nil && ip.Name != "old" {
			return nil, m.failAttach
		}
		if inst.StaticIPv4 {
			return nil, errors.New("instance already has a Static IP")
		}
		ip.AttachedTo = name
		m.ips[ip.Name] = ip
		inst.IPv4, inst.StaticIPv4 = ip.Address, true
	case providers.LightsailDetachIP:
		if ip.AttachedTo != name {
			return nil, errors.New("detaching from the wrong instance")
		}
		ip.AttachedTo = ""
		m.ips[ip.Name] = ip
		inst.IPv4, inst.StaticIPv4 = "198.51.100.90", false
	case providers.LightsailReleaseIP:
		if ip.AttachedTo != "" {
			return nil, errors.New("releasing an attached IP")
		}
		delete(m.ips, ip.Name)
	}
	m.instances[ref] = inst
	return nil, nil
}

func setupLightsailIPs(t *testing.T, static, managed bool) (*Orchestrator, *mockLightsailIPs, *awsTestDest, *models.Server) {
	t.Helper()
	o, cloud, _, dest, acc, s := setupAWS(t, "aws_lightsail")
	m := &mockLightsailIPs{mockAWS: cloud, ips: map[string]providers.LightsailStaticIP{}}
	o.Provider = func(*models.ProviderAccount) (providers.Provider, error) { return m, nil }
	if err := o.DB.Model(acc).Update("lightsail_static_ip_rotation", true).Error; err != nil {
		t.Fatal(err)
	}
	s.UploadedAt, s.UploadedIP, s.AWSPublications = timeNow(), s.IPv4, `{"11":[false]}`
	if static {
		inst := m.instances[s.ProviderRef]
		inst.StaticIPv4 = true
		m.instances[s.ProviderRef] = inst
		ip := providers.LightsailStaticIP{Name: "old", ARN: "arn:original:old", AttachedTo: "first", Address: s.IPv4}
		m.ips[ip.Name] = ip
		if managed {
			s.LightsailStaticIPName, s.LightsailStaticIPARN = ip.Name, ip.ARN
		}
	}
	if err := o.DB.Model(s).Select("uploaded_at", "uploaded_ip", "aws_publications", "lightsail_static_ip_name", "lightsail_static_ip_arn").Updates(s).Error; err != nil {
		t.Fatal(err)
	}
	return o, m, dest, s
}

func runLightsailJob(t *testing.T, o *Orchestrator, s *models.Server, action, source, want string) {
	t.Helper()
	job, err := o.QueueAWSPower(s, action, source)
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != want {
		t.Fatalf("%s job status %s, want %s (%s)", action, result.Status, want, result.Error)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
}

func TestLightsailStaticIPRoutesManualFilteredAndTrafficRotations(t *testing.T) {
	for _, test := range []struct{ name, action, source string }{
		{"manual", "rotate", "panel"},
		{"filtered", "rotate", "auto"},
		{"traffic", "traffic", "auto"},
	} {
		t.Run(test.name, func(t *testing.T) {
			o, m, dest, s := setupLightsailIPs(t, true, false)
			const used = 120
			if err := o.DB.Model(s).Update("traffic_up", used).Error; err != nil {
				t.Fatal(err)
			}
			runLightsailJob(t, o, s, test.action, test.source, models.JobDone)
			want := []providers.LightsailIPAction{providers.LightsailAllocateIP, providers.LightsailDetachIP, providers.LightsailAttachIP}
			if !slices.Equal(m.changes, want) || len(m.operations) != 0 {
				t.Fatalf("unexpected AWS operations: %v %v", m.changes, m.operations)
			}
			if old := m.ips["old"]; old.ARN == "" || old.AttachedTo != "" {
				t.Fatal("manually allocated IP was not preserved")
			}
			if s.Status != models.ServerActive || s.IPv4 == "198.51.100.10" || s.UploadedIP != s.IPv4 || s.RotateCount != 1 ||
				s.LightsailStaticIPARN == "" || len(dest.replaced) != 1 {
				t.Fatalf("failed to record IP and restore publication: %s %s %s", s.Status, s.IPv4, s.UploadedIP)
			}
			if (test.action == "traffic" && s.TrafficUp != 0) || (test.action != "traffic" && s.TrafficUp != used) {
				t.Fatalf("unexpected traffic counter after %s: %d", test.action, s.TrafficUp)
			}
		})
	}
}

func TestLightsailStaticIPPublishesWithStaleInstanceAddress(t *testing.T) {
	for _, reportedIP := range []string{"198.51.100.10", ""} {
		t.Run(fmt.Sprintf("instance reports %q", reportedIP), func(t *testing.T) {
			o, m, dest, s := setupLightsailIPs(t, false, false)
			m.instanceView = func(inst providers.AWSInstance) providers.AWSInstance {
				if inst.StaticIPv4 {
					inst.IPv4, inst.StaticIPv4 = reportedIP, false
					if reportedIP == "" {
						inst.Issue = providers.AWSNoPublicIPv4
					}
				}
				return inst
			}
			var verifiedIP string
			o.Check = func(_ context.Context, ip string, port int) *checker.Result {
				verifiedIP = ip
				return &checker.Result{Host: ip, Port: port, Verdict: checker.Healthy, OK: true}
			}
			runLightsailJob(t, o, s, "rotate", "panel", models.JobDone)
			ip := m.instances[s.ProviderRef].IPv4
			want := []providers.LightsailIPAction{providers.LightsailAllocateIP, providers.LightsailAttachIP}
			if s.Status != models.ServerActive || s.IPv4 != ip || verifiedIP != ip || s.UploadedIP != ip ||
				len(dest.replaced) != 1 || !slices.Equal(m.changes, want) {
				t.Fatalf("expected attached address %s, got server %s (%s), verified %s, published %s, actions %v", ip, s.IPv4, s.Status, verifiedIP, s.UploadedIP, m.changes)
			}
		})
	}
}

func TestLightsailStaticIPRechecksAttachmentBeforePublication(t *testing.T) {
	o, m, dest, s := setupLightsailIPs(t, false, false)
	previous := s.UploadedIP
	o.Check = func(_ context.Context, ip string, port int) *checker.Result {
		for name, row := range m.ips {
			row.AttachedTo = ""
			m.ips[name] = row
		}
		return &checker.Result{Host: ip, Port: port, Verdict: checker.Healthy, OK: true}
	}
	runLightsailJob(t, o, s, "rotate", "panel", models.JobFailed)
	if s.Status != models.ServerAWSRecovery || s.UploadedIP != previous || len(dest.replaced) != 0 ||
		!strings.Contains(s.LastError, "verified Lightsail address changed before publication") {
		t.Fatalf("detached address was not rejected before publication: %s %s %q", s.Status, s.UploadedIP, s.LastError)
	}
}

func TestLightsailStaticIPQuotaFailureLeavesCurrentAddressServing(t *testing.T) {
	o, m, dest, s := setupLightsailIPs(t, true, true)
	m.failAllocate = errors.Join(providers.ErrLightsailIPRejected, providers.ErrLightsailStaticIPQuota)
	runLightsailJob(t, o, s, "rotate", "auto", models.JobFailed)
	if s.Status != models.ServerActive || s.IPv4 != "198.51.100.10" || m.ips["old"].AttachedTo != "first" ||
		len(dest.active) != 0 || !slices.Equal(m.changes, []providers.LightsailIPAction{providers.LightsailAllocateIP}) {
		t.Fatalf("quota failure changed the active server or destination: %s %v %v", s.Status, m.changes, dest.active)
	}
	if _, err := o.QueueAWSPower(s, "rotate", "auto"); err == nil {
		t.Fatal("automatic rotation was immediately retried after the AWS rejection")
	}
}

func TestLightsailStaticIPQuotaFallsBackToDynamicPublicAddress(t *testing.T) {
	o, m, dest, s := setupLightsailIPs(t, false, false)
	m.failAllocate = errors.Join(providers.ErrLightsailIPRejected, providers.ErrLightsailStaticIPQuota)
	m.next = []string{"198.51.100.27"}
	runLightsailJob(t, o, s, "rotate", "panel", models.JobDone)
	if !slices.Equal(m.changes, []providers.LightsailIPAction{providers.LightsailAllocateIP}) ||
		!slices.Equal(m.operations, []string{"stop", "start"}) || s.IPv4 != "198.51.100.27" ||
		s.UploadedIP != s.IPv4 || s.RotateCount != 1 || len(dest.replaced) != 1 {
		t.Fatalf("dynamic fallback did not publish the AWS address: %v / %v / %s / %s", m.changes, m.operations, s.IPv4, s.UploadedIP)
	}
}

func TestLightsailStaticIPRestoresPreviousIPOnAttachFailure(t *testing.T) {
	o, m, dest, s := setupLightsailIPs(t, true, false)
	m.failAttach = fmt.Errorf("%w: attachment denied", providers.ErrLightsailIPRejected)
	runLightsailJob(t, o, s, "rotate", "panel", models.JobFailed)
	if s.Status != models.ServerActive || s.IPv4 != "198.51.100.10" || m.ips["old"].AttachedTo != "first" || len(m.ips) != 1 ||
		len(m.operations) != 0 || !slices.Equal(dest.active, []string{"198.51.100.10:false", "198.51.100.10:true"}) {
		t.Fatalf("previous IP/publication not restored: %s %s %v", s.Status, s.IPv4, dest.active)
	}
}

func TestLightsailStaticIPChecksDynamicAddressOnFailedFirstCutover(t *testing.T) {
	o, m, dest, s := setupLightsailIPs(t, false, false)
	if err := o.Settings.Set(map[string]string{settings.RotateMaxAttempts: "1"}); err != nil {
		t.Fatal(err)
	}
	o.Check = func(_ context.Context, ip string, port int) *checker.Result {
		verdict := checker.Filtered
		if ip == "198.51.100.90" {
			verdict = checker.Healthy
		}
		return &checker.Result{Host: ip, Port: port, Verdict: verdict, OK: verdict == checker.Healthy}
	}
	runLightsailJob(t, o, s, "rotate", "panel", models.JobFailed)
	if s.Status != models.ServerActive || s.IPv4 != "198.51.100.90" || s.UploadedIP != s.IPv4 ||
		len(m.ips) != 0 || len(m.operations) != 0 || len(dest.replaced) != 1 {
		t.Fatalf("dynamic rollback used a stale address: %s %s %s, %v", s.Status, s.IPv4, s.UploadedIP, m.changes)
	}
}

func TestLightsailStaticIPRetriesFilteredCandidateWithoutPowerCycling(t *testing.T) {
	o, m, dest, s := setupLightsailIPs(t, true, false)
	if err := o.Settings.Set(map[string]string{settings.RotateMaxAttempts: "2"}); err != nil {
		t.Fatal(err)
	}
	o.Check = func(_ context.Context, ip string, port int) *checker.Result {
		verdict := checker.Healthy
		if ip == "198.51.100.11" {
			verdict = checker.Filtered
		}
		return &checker.Result{Host: ip, Port: port, Verdict: verdict, OK: verdict == checker.Healthy}
	}
	runLightsailJob(t, o, s, "rotate", "auto", models.JobDone)
	want := []providers.LightsailIPAction{
		providers.LightsailAllocateIP, providers.LightsailDetachIP, providers.LightsailAttachIP,
		providers.LightsailDetachIP, providers.LightsailAttachIP, providers.LightsailReleaseIP,
		providers.LightsailAllocateIP, providers.LightsailDetachIP, providers.LightsailAttachIP,
	}
	if !slices.Equal(m.changes, want) || len(m.operations) != 0 || s.IPv4 != "198.51.100.17" ||
		s.Status != models.ServerActive || s.RotateCount != 1 || len(dest.replaced) != 1 || len(m.ips) != 2 {
		t.Fatalf("retry failed to publish the second IP: status=%s IP=%s changes=%v", s.Status, s.IPv4, m.changes)
	}
}

func TestLightsailStaticIPResumesAmbiguousAllocationAndPublication(t *testing.T) {
	o, m, dest, s := setupLightsailIPs(t, true, true)
	m.loseAllocate = true
	runLightsailJob(t, o, s, "traffic", "auto", models.JobFailed)
	if s.Status != models.ServerAWSRecovery || len(m.ips) != 2 || m.ips["old"].AttachedTo != "first" || len(dest.active) != 0 {
		t.Fatal("uncertain allocation changed the instance or published address")
	}
	dest.failMove = true
	runLightsailJob(t, o, s, "resume", "panel", models.JobFailed)
	if s.IPv4 == "198.51.100.10" || s.UploadedIP == s.IPv4 || len(m.ips) != 2 {
		t.Fatal("publication failure did not retain the successful cutover and old IP")
	}
	if err := o.DB.Model(s).Update("traffic_up", 42).Error; err != nil {
		t.Fatal(err)
	}
	dest.failMove = false
	runLightsailJob(t, o, s, "resume", "panel", models.JobDone)
	want := []providers.LightsailIPAction{providers.LightsailAllocateIP, providers.LightsailDetachIP, providers.LightsailAttachIP, providers.LightsailReleaseIP}
	if !slices.Equal(m.changes, want) || len(m.ips) != 1 || s.TrafficUp != 42 || s.RotateCount != 1 || s.UploadedIP != s.IPv4 {
		t.Fatalf("resume replayed a completed phase: %v, traffic %d", m.changes, s.TrafficUp)
	}
}

func TestLightsailStaticIPManualStartAcceptsTheSameAddress(t *testing.T) {
	o, m, _, s := setupLightsailIPs(t, true, true)
	runLightsailJob(t, o, s, "stop", "panel", models.JobDone)
	m.next = []string{"198.51.100.10"}
	runLightsailJob(t, o, s, "start", "panel", models.JobDone)
	if !slices.Equal(m.operations, []string{"stop", "start"}) || len(m.changes) != 0 || s.Status != models.ServerActive || s.RotateCount != 0 {
		t.Fatalf("manual start attempted an IP change: %v %v", m.operations, m.changes)
	}
}

func TestLightsailStartSavesAWSAddressBeforeSSHVerification(t *testing.T) {
	o, m, _, s := setupLightsailIPs(t, false, false)
	runLightsailJob(t, o, s, "stop", "panel", models.JobDone)
	m.next = []string{"198.51.100.27"}
	connect := o.Connect
	o.Connect = func(_ context.Context, server *models.Server) (Remote, string, error) {
		if server.IPv4 != "198.51.100.27" {
			t.Errorf("SSH used %s instead of the current Lightsail address", server.IPv4)
		}
		return nil, "", errors.New("SSH unavailable")
	}
	runLightsailJob(t, o, s, "start", "panel", models.JobFailed)
	if s.IPv4 != "198.51.100.27" || s.RotateCount != 1 || s.UploadedIP != "198.51.100.10" {
		t.Fatalf("unverified start changed the wrong address fields: %s / %s / %d", s.IPv4, s.UploadedIP, s.RotateCount)
	}
	o.Connect = connect
	runLightsailJob(t, o, s, "resume", "panel", models.JobDone)
	if !slices.Equal(m.operations, []string{"stop", "start"}) || len(m.changes) != 0 || s.UploadedIP != s.IPv4 || s.RotateCount != 1 {
		t.Fatalf("resume replayed the start or lost the public address: %v / %s / %s / %d", m.operations, s.IPv4, s.UploadedIP, s.RotateCount)
	}
}

func TestLightsailSyncUsesAddressChangedOutsideMicroServer(t *testing.T) {
	o, m, _, s := setupLightsailIPs(t, false, false)
	inst := m.instances[s.ProviderRef]
	inst.IPv4 = "198.51.100.27"
	m.instances[s.ProviderRef] = inst
	connect := o.Connect
	o.Connect = func(ctx context.Context, server *models.Server) (Remote, string, error) {
		if server.IPv4 != inst.IPv4 {
			return nil, "", fmt.Errorf("SSH got stale IPv4 %s", server.IPv4)
		}
		return connect(ctx, server)
	}
	job, err := o.Engine.Enqueue(KindSync, &s.ID, struct{}{}, "panel")
	if err != nil {
		t.Fatal(err)
	}
	if result := waitJob(t, o, job.ID); result.Status != models.JobDone {
		t.Fatalf("sync failed: %s", result.Error)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	if s.IPv4 != inst.IPv4 || s.UploadedIP != inst.IPv4 || len(m.operations) != 0 {
		t.Fatalf("sync did not adopt the current AWS address: %s / %s / %v", s.IPv4, s.UploadedIP, m.operations)
	}
}
