package orchestrator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"microserver/internal/models"
	"microserver/internal/services/providers"
	"microserver/internal/services/xui"
)

type mockLightsailFirewall struct {
	*mockAWS
	mu     sync.Mutex
	rules  map[string][]providers.LightsailFirewallRule
	writes map[string][]models.LightsailPort
	deny   int
}

func (m *mockLightsailFirewall) FirewallRules(_ context.Context, ref, identity string) ([]providers.LightsailFirewallRule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.instances[ref].Identity != identity {
		return nil, errors.New("wrong instance")
	}
	return slices.Clone(m.rules[ref]), nil
}

func (m *mockLightsailFirewall) OpenIPv4Port(_ context.Context, ref, identity, protocol string, port int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.instances[ref].Identity != identity {
		return errors.New("wrong instance")
	}
	if port == m.deny {
		return errors.New("AccessDeniedException")
	}
	m.writes[ref] = append(m.writes[ref], models.LightsailPort{Port: port, Protocol: protocol})
	m.rules[ref] = append(m.rules[ref], providers.LightsailFirewallRule{
		FromPort: port, ToPort: port, Protocol: protocol, State: "open", IPv4: []string{providers.LightsailPublicIPv4},
	})
	return nil
}

func TestLightsailNetworkProfileQueuesAndAppliesAcrossAccount(t *testing.T) {
	o, aws, panel, _, acc, running := setupAWS(t, "aws_lightsail")
	ctx := context.Background()
	const stoppedRef = "eu-west-2/stopped"
	aws.instances[stoppedRef] = providers.AWSInstance{
		Identity: "arn:aws:stopped", Instance: providers.Instance{Ref: stoppedRef, Region: "eu-west-2", Status: "stopped"},
	}
	firewall := &mockLightsailFirewall{mockAWS: aws, rules: map[string][]providers.LightsailFirewallRule{
		running.ProviderRef: {
			{FromPort: 8000, ToPort: 8100, Protocol: "tcp", State: "open", IPv4: []string{"192.0.2.0/24"}},
			{FromPort: 8443, ToPort: 8443, Protocol: "tcp", State: "open", IPv6: []string{"2001:db8::/32"}},
		},
	}, writes: make(map[string][]models.LightsailPort), deny: 9443}
	o.Provider = func(*models.ProviderAccount) (providers.Provider, error) { return firewall, nil }
	stopped := &models.Server{ProviderRef: stoppedRef, AWSIdentity: "arn:aws:stopped", ProviderAccountID: acc.ID, XUIPort: 2053}
	if job, err := o.AttachAWS(ctx, stopped, "test"); err != nil || job != nil {
		t.Fatalf("stopped attachment returned %+v, %v", job, err)
	}
	foreign := models.ProviderAccount{Name: "Foreign account", Type: "aws_lightsail", Enabled: true}
	if err := o.DB.Create(&foreign).Error; err != nil {
		t.Fatal(err)
	}
	for _, s := range []models.Server{
		{ProviderAccountID: foreign.ID, AWSIdentity: "arn:aws:foreign", Status: models.ServerActive},
		{ProviderAccountID: acc.ID, AWSIdentity: "arn:aws:deleted", Status: models.ServerDeleted},
	} {
		if err := o.DB.Create(&s).Error; err != nil {
			t.Fatal(err)
		}
	}

	templates := []models.InboundTemplate{
		{Scope: InboundAWS, Remark: "managed UDP", Enabled: true, Protocol: "vless", Port: 4443, StreamSettings: `{"network":"kcp"}`},
		{Scope: InboundAWS, Remark: "loopback", Enabled: true, Protocol: "vless", Port: 5555},
		{Scope: InboundAWS, Remark: "not yet synced", Enabled: true, Protocol: "vless", Port: 6666},
	}
	if err := o.DB.Create(&templates).Error; err != nil {
		t.Fatal(err)
	}
	panel.inbounds = []xui.Inbound{
		{Port: 4443, Remark: ManagedPrefix + "managed UDP", Enable: true, Protocol: "vless", StreamSettings: `{"network":"kcp"}`},
		{Port: 5555, Remark: ManagedPrefix + "loopback", Enable: true, Protocol: "vless", Listen: "127.0.0.1"},
		{Port: 6666, Remark: "unmanaged", Enable: true, Protocol: "vless"},
	}
	profile := models.LightsailNetworkProfile{Enabled: true, Ports: []models.LightsailPort{
		{Port: 22, Protocol: "tcp"}, {Port: 2053, Protocol: "tcp"}, {Port: 8080, Protocol: "tcp"},
		{Port: 8443, Protocol: "tcp"}, {Port: 9443, Protocol: "tcp"},
	}}
	queued, err := o.SaveLightsailNetworkProfile(acc.ID, profile, "test")
	if err != nil || len(queued) != 2 || *queued[0].ServerID != running.ID || *queued[1].ServerID != stopped.ID {
		t.Fatalf("queued %v, err %v", queued, err)
	}
	for _, job := range queued {
		if done := waitJob(t, o, job.ID); done.Status != models.JobFailed || !strings.Contains(done.Error, "9443/tcp: AccessDeniedException") {
			t.Fatalf("expected partial failure: %+v", done)
		}
	}
	var saved models.ProviderAccount
	if err := o.DB.First(&saved, acc.ID).Error; err != nil || !saved.LightsailNetworkProfile.Enabled || !slices.Equal(saved.LightsailNetworkProfile.Ports, profile.Ports) {
		t.Fatalf("saved profile: %+v, %v", saved.LightsailNetworkProfile, err)
	}
	for _, s := range []*models.Server{running, stopped} {
		var fresh models.Server
		if err := o.DB.First(&fresh, s.ID).Error; err != nil {
			t.Fatal(err)
		}
		report := fresh.LightsailNetworkReport
		if report == nil || report.InboundsPending != (s.ID == stopped.ID) {
			t.Fatalf("server %d report: %+v", s.ID, report)
		}
		if report.Ports[0].Status != "protected" || report.Ports[1].Status != "protected" {
			t.Fatalf("management ports weren't reported as protected: %+v", report.Ports)
		}
	}
	if got := firewall.writes[running.ProviderRef]; !slices.Equal(got, []models.LightsailPort{{Port: 4443, Protocol: "udp"}, {Port: 8443, Protocol: "tcp"}}) {
		t.Fatalf("running instance wrote %+v", got)
	}
	if got := firewall.writes[stoppedRef]; !slices.Equal(got, []models.LightsailPort{{Port: 8080, Protocol: "tcp"}, {Port: 8443, Protocol: "tcp"}}) {
		t.Fatalf("stopped instance wrote %+v", got)
	}
	firewall.deny = 0
	profile.Ports = profile.Ports[:len(profile.Ports)-1]
	queued, err = o.SaveLightsailNetworkProfile(acc.ID, profile, "test")
	if err != nil || len(queued) != 2 {
		t.Fatalf("rerun queued %v, err %v", queued, err)
	}
	for _, job := range queued {
		if done := waitJob(t, o, job.ID); done.Status != models.JobDone {
			t.Fatalf("rerun failed: %+v", done)
		}
	}
	if len(firewall.writes[running.ProviderRef]) != 2 || len(firewall.writes[stoppedRef]) != 2 {
		t.Fatalf("reapply added rules: %+v", firewall.writes)
	}

	aws.next = []string{"192.0.2.200"}
	start, err := o.QueueAWSPower(stopped, "start", "test")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, o, start.ID); done.Status != models.JobDone {
		t.Fatalf("first start failed: %+v", done)
	}
	if got := firewall.writes[stoppedRef]; !slices.Equal(got, []models.LightsailPort{
		{Port: 8080, Protocol: "tcp"}, {Port: 8443, Protocol: "tcp"}, {Port: 4443, Protocol: "udp"},
	}) {
		t.Fatalf("first start wrote %+v", got)
	}
	var fresh models.Server
	if err := o.DB.First(&fresh, stopped.ID).Error; err != nil || fresh.LightsailNetworkReport == nil ||
		fresh.LightsailNetworkReport.InboundsPending || fresh.LightsailNetworkReport.JobID != start.ID {
		t.Fatalf("first start report: %+v, %v", fresh.LightsailNetworkReport, err)
	}
}

func TestLightsailNetworkUsesNewTemplatePortsAfterAttachAndSync(t *testing.T) {
	o, aws, _, _, acc, _ := setupAWS(t, "aws_lightsail")
	ctx := context.Background()
	const ref = "eu-west-2/new"
	aws.instances[ref] = providers.AWSInstance{
		Identity: "arn:aws:new", Instance: providers.Instance{Ref: ref, Region: "eu-west-2", Status: "running", IPv4: "192.0.2.10"},
	}
	firewall := &mockLightsailFirewall{mockAWS: aws, rules: make(map[string][]providers.LightsailFirewallRule), writes: make(map[string][]models.LightsailPort)}
	o.Provider = func(*models.ProviderAccount) (providers.Provider, error) { return firewall, nil }
	acc.LightsailNetworkProfile = models.LightsailNetworkProfile{Enabled: true, Ports: []models.LightsailPort{{Port: 8443, Protocol: "tcp"}}}
	if err := o.DB.Model(acc).Select("LightsailNetworkProfile").Updates(acc).Error; err != nil {
		t.Fatal(err)
	}
	s := &models.Server{ProviderRef: ref, AWSIdentity: "arn:aws:new", ProviderAccountID: acc.ID, XUIPort: 2053}
	job, err := o.AttachAWS(ctx, s, "test")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, o, job.ID); done.Status != models.JobDone {
		t.Fatalf("attach failed: %+v", done)
	}
	template := models.InboundTemplate{Scope: InboundAWS, Remark: "New", Enabled: true, Protocol: "shadowsocks", Port: 8444,
		Settings: `{"network":"tcp,udp"}`, StreamSettings: `{"network":"tcp"}`}
	if err := o.DB.Create(&template).Error; err != nil {
		t.Fatal(err)
	}
	job, err = o.Engine.Enqueue(KindSync, &s.ID, struct{}{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, o, job.ID); done.Status != models.JobDone {
		t.Fatalf("sync failed: %+v", done)
	}
	if got := firewall.writes[ref]; !slices.Equal(got, []models.LightsailPort{
		{Port: 8443, Protocol: "tcp"}, {Port: 8444, Protocol: "tcp"}, {Port: 8444, Protocol: "udp"},
	}) {
		t.Fatalf("attach and sync wrote %+v", got)
	}
}
