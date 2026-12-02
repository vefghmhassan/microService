package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/providers"
	"microserver/internal/services/xui"
)

var (
	ErrLightsailNetworkUnavailable = errors.New("سرور یا حساب Lightsail در دسترس نیست")
	ErrLightsailNetworkDisabled    = errors.New("پروفایل شبکهٔ Lightsail غیرفعال است")
)

func NormalizeLightsailPorts(ports []models.LightsailPort) ([]models.LightsailPort, error) {
	out := make([]models.LightsailPort, 0, len(ports))
	for _, p := range ports {
		p.Protocol = strings.ToLower(strings.TrimSpace(p.Protocol))
		if p.Port < 1 || p.Port > 65535 || (p.Protocol != "tcp" && p.Protocol != "udp") {
			return nil, errors.New("پورت باید بین ۱ تا ۶۵۵۳۵ و پروتکل TCP یا UDP باشد")
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b models.LightsailPort) int {
		if a.Port != b.Port {
			return a.Port - b.Port
		}
		return strings.Compare(a.Protocol, b.Protocol)
	})
	return slices.Compact(out), nil
}

func (o *Orchestrator) SaveLightsailNetworkProfile(id uint, profile models.LightsailNetworkProfile, source string) ([]*models.Job, error) {
	o.awsQueueMu.Lock()
	queued := []*models.Job{}
	err := o.DB.Transaction(func(tx *gorm.DB) error {
		var acc models.ProviderAccount
		if err := tx.First(&acc, id).Error; err != nil {
			return err
		}
		if acc.Type != "aws_lightsail" || (profile.Enabled && !acc.Enabled) {
			return ErrLightsailNetworkUnavailable
		}
		pending, err := o.pendingAWSPurge(id)
		if err != nil {
			return err
		}
		if pending != nil {
			return ErrAWSPurgePending
		}
		acc.LightsailNetworkProfile = profile
		if err := tx.Model(&acc).Select("LightsailNetworkProfile").Updates(&acc).Error; err != nil {
			return err
		}
		if !profile.Enabled {
			return nil
		}
		var ids []uint
		if err := tx.Model(&models.Server{}).
			Where("provider_account_id = ? AND aws_identity <> '' AND status NOT IN ?", id,
				[]string{models.ServerDeleting, models.ServerDeleted}).Order("id").Pluck("id", &ids).Error; err != nil {
			return err
		}
		for _, sid := range ids {
			job, err := o.Engine.CreateQueued(tx, KindLightsailNetwork, &sid, struct{}{}, source)
			if err != nil {
				return err
			}
			queued = append(queued, job)
		}
		return nil
	})
	o.awsQueueMu.Unlock()
	if err != nil {
		return nil, err
	}
	for _, job := range queued {
		o.Engine.Dispatch(job)
	}
	return queued, nil
}

func (o *Orchestrator) QueueLightsailNetwork(id uint, source string) (*models.Job, error) {
	o.awsQueueMu.Lock()
	defer o.awsQueueMu.Unlock()
	var s models.Server
	if err := o.DB.Preload("ProviderAccount").First(&s, id).Error; err != nil {
		return nil, err
	}
	if !s.IsLightsail() || !s.ProviderAccount.Enabled || s.Status == models.ServerDeleting || s.Status == models.ServerDeleted {
		return nil, ErrLightsailNetworkUnavailable
	}
	if !s.ProviderAccount.LightsailNetworkProfile.Enabled {
		return nil, ErrLightsailNetworkDisabled
	}
	var queued models.Job
	err := o.DB.Where("server_id = ? AND kind = ? AND status IN ?", id, KindLightsailNetwork,
		[]string{models.JobQueued, models.JobRunning}).Order("id DESC").First(&queued).Error
	if err == nil {
		return &queued, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	return o.Engine.Enqueue(KindLightsailNetwork, &id, struct{}{}, source)
}

func (o *Orchestrator) lightsailFirewall(acc *models.ProviderAccount) (providers.LightsailFirewall, error) {
	if acc == nil || !acc.Enabled || acc.Type != "aws_lightsail" {
		return nil, ErrLightsailNetworkUnavailable
	}
	p, err := o.Provider(acc)
	if err != nil {
		return nil, err
	}
	firewall, ok := p.(providers.LightsailFirewall)
	if !ok {
		return nil, ErrLightsailNetworkUnavailable
	}
	return firewall, nil
}

func (o *Orchestrator) LightsailFirewallRules(ctx context.Context, s *models.Server) ([]providers.LightsailFirewallRule, error) {
	if !s.IsLightsail() || s.Status == models.ServerDeleted || s.Status == models.ServerDeleting {
		return nil, ErrLightsailNetworkUnavailable
	}
	firewall, err := o.lightsailFirewall(s.ProviderAccount)
	if err != nil {
		return nil, err
	}
	return firewall.FirewallRules(ctx, s.ProviderRef, s.AWSIdentity)
}

func lightsailNetworkEnabled(s *models.Server) bool {
	return s.IsLightsail() && s.ProviderAccount.Enabled && s.ProviderAccount.LightsailNetworkProfile.Enabled
}

func (o *Orchestrator) lightsailNetworkJob(ctx context.Context, r *jobs.Run) error {
	if r.Job.ServerID == nil {
		return errors.New("Lightsail network job requires a server")
	}
	defer o.awsLock(*r.Job.ServerID)()
	s, err := o.loadServer(r)
	if err != nil {
		return err
	}
	if !lightsailNetworkEnabled(s) || s.Status == models.ServerDeleted || s.Status == models.ServerDeleting {
		return nil
	}

	ports, deferred, inboundErr := o.readLightsailInboundPorts(ctx, s)
	return o.reconcileLightsailNetwork(ctx, r, s, ports, deferred, inboundErr)
}

func (o *Orchestrator) readLightsailInboundPorts(ctx context.Context, s *models.Server) ([]models.LightsailPort, bool, error) {
	if s.Role == models.RoleMaster {
		return nil, false, nil
	}
	if s.XUIPort == 0 {
		return nil, true, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	life, err := o.awsClient(s.ProviderAccount)
	if err != nil {
		return nil, false, err
	}
	inst, err := inspectAWS(ctx, life, s)
	if err != nil {
		return nil, false, err
	}
	if inst.Status != "running" {
		return nil, true, nil
	}
	candidate := *s
	candidate.IPv4 = inst.IPv4
	remote, panel, err := o.RemoteFor(ctx, &candidate)
	if err != nil {
		return nil, false, awsSSHError(err)
	}
	defer remote.Close()
	inbounds, err := panel.ListInbounds(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("خواندن اینباندهای 3x-ui: %w", err)
	}
	ports, err := o.matchLightsailInbounds(&candidate, inbounds)
	return ports, false, err
}

func (o *Orchestrator) matchLightsailInbounds(s *models.Server, inbounds []xui.Inbound) ([]models.LightsailPort, error) {
	if s.Role == models.RoleMaster {
		return nil, nil
	}
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		return nil, err
	}
	running := make(map[int]xui.Inbound)
	for _, in := range inbounds {
		listen := strings.TrimSpace(in.Listen)
		addr, ipErr := netip.ParseAddr(strings.Trim(listen, "[]"))
		if in.Enable && (in.NodeID == nil || *in.NodeID == 0) &&
			(listen == "" || (ipErr == nil && !addr.Unmap().IsLoopback() && (addr.IsUnspecified() || addr.Unmap().Is4()))) {
			running[in.Port] = in
		}
	}
	var ports []models.LightsailPort
	for _, t := range snap.For(s).Inbounds {
		in, ok := running[t.Port]
		if t.Enabled && ok && in.Protocol == t.Protocol && strings.TrimPrefix(in.Remark, ManagedPrefix) == t.Remark {
			ports = appendLightsailInboundPorts(ports, in.Port, in.Protocol, string(in.Settings), string(in.StreamSettings))
		}
	}
	return ports, nil
}

func lightsailTemplatePorts(snap *Snapshot) []models.LightsailPort {
	var ports []models.LightsailPort
	for _, t := range snap.Inbounds {
		if t.Enabled {
			ports = appendLightsailInboundPorts(ports, t.Port, t.Protocol, t.Settings, t.StreamSettings)
		}
	}
	return ports
}

func appendLightsailInboundPorts(ports []models.LightsailPort, port int, protocol, settings, stream string) []models.LightsailPort {
	if port < 1 || port > 65535 {
		return ports
	}
	var transport, config struct{ Network string }
	_ = json.Unmarshal([]byte(stream), &transport)
	_ = json.Unmarshal([]byte(settings), &config)
	switch {
	case protocol == "hysteria" || protocol == "hysteria2" || transport.Network == "kcp" ||
		transport.Network == "mkcp" || transport.Network == "quic" || transport.Network == "hysteria" || transport.Network == "hysteria2":
		return append(ports, models.LightsailPort{Port: port, Protocol: "udp"})
	case protocol == "shadowsocks" && (transport.Network == "" || transport.Network == "tcp" || transport.Network == "raw"):
		for _, network := range strings.Split(config.Network, ",") {
			if network = strings.TrimSpace(network); network == "tcp" || network == "udp" {
				ports = append(ports, models.LightsailPort{Port: port, Protocol: network})
			}
		}
		if config.Network != "" {
			return ports
		}
	}
	return append(ports, models.LightsailPort{Port: port, Protocol: "tcp"})
}

func lightsailIPv4Coverage(port models.LightsailPort, rules []providers.LightsailFirewallRule) string {
	var coverage string
	for _, rule := range rules {
		if rule.State == "closed" || (rule.Protocol != port.Protocol && rule.Protocol != "all") {
			continue
		}
		allPorts := rule.Protocol == "all" && rule.FromPort == -1 && rule.ToPort == -1
		if !allPorts && (port.Port < rule.FromPort || port.Port > rule.ToPort) {
			continue
		}
		if slices.Contains(rule.IPv4, providers.LightsailPublicIPv4) {
			return "open"
		}
		// If AWS returns a rule without source metadata, preserve it as well.
		if len(rule.IPv4) > 0 || len(rule.Aliases) > 0 || len(rule.IPv6) == 0 {
			coverage = "restricted"
		}
	}
	return coverage
}

func (o *Orchestrator) reconcileLightsailNetwork(ctx context.Context, r *jobs.Run, s *models.Server, inbounds []models.LightsailPort, deferred bool, inboundErr error) error {
	if !s.IsLightsail() {
		return nil
	}
	var acc models.ProviderAccount
	if err := o.DB.First(&acc, s.ProviderAccountID).Error; err != nil {
		return err
	}
	profile := acc.LightsailNetworkProfile
	if !profile.Enabled || !acc.Enabled {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	r.Step("apply Lightsail firewall rules")
	profilePorts := profile.Ports
	// Until setup discovers the panel port, a preset could expose the admin UI.
	if s.AWSSetup != "" && s.XUIPort == 0 {
		profilePorts, deferred = nil, true
	}
	ports, err := NormalizeLightsailPorts(append(slices.Clone(profilePorts), inbounds...))
	results := []models.LightsailPortResult{}
	if err == nil && len(ports) > 0 {
		results, err = o.applyLightsailPorts(ctx, &acc, s, ports)
	}
	if results == nil {
		results = []models.LightsailPortResult{}
	}
	resultErr := errors.Join(inboundErr, err)
	report := &models.LightsailNetworkReport{
		JobID: r.Job.ID, AppliedAt: time.Now(), InboundsPending: deferred, Ports: results,
	}
	if resultErr != nil {
		report.Error = resultErr.Error()
	}
	s.LightsailNetworkReport = report
	saveErr := o.DB.Model(s).Select("LightsailNetworkReport").Updates(s).Error
	r.PublishServer(s)
	if deferred {
		r.Info("Lightsail: inbound rules will be checked when the instance starts")
	}
	if err == nil {
		r.Info("Lightsail: checked %d firewall rules", len(results))
	}
	return errors.Join(resultErr, saveErr)
}

func (o *Orchestrator) applyLightsailPorts(ctx context.Context, acc *models.ProviderAccount, s *models.Server, ports []models.LightsailPort) ([]models.LightsailPortResult, error) {
	firewall, err := o.lightsailFirewall(acc)
	if err != nil {
		return nil, err
	}
	rules, err := firewall.FirewallRules(ctx, s.ProviderRef, s.AWSIdentity)
	if err != nil {
		return nil, fmt.Errorf("خواندن Ruleهای Lightsail: %w", err)
	}
	results := make([]models.LightsailPortResult, 0, len(ports))
	var requested []int
	for _, p := range ports {
		result := models.LightsailPortResult{LightsailPort: p, Status: lightsailIPv4Coverage(p, rules)}
		if (p.Port == s.XUIPort || (p.Port == 22 && p.Protocol == "tcp")) && result.Status == "" {
			result.Status = "protected"
		}
		if result.Status == "" {
			requested = append(requested, len(results))
		}
		results = append(results, result)
	}
	if len(requested) == 0 {
		return results, nil
	}

	accepted := make(map[int]bool)
	for _, idx := range requested {
		result := &results[idx]
		err := o.DB.WithContext(ctx).Where("id = ? AND enabled = ? AND updated_at = ?", acc.ID, true, acc.UpdatedAt).
			Select("id").Take(&models.ProviderAccount{}).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			err = errors.New("حساب یا پروفایل هنگام اعمال تغییر کرد. اعمال دوباره را اجرا کنید")
		}
		if err == nil {
			err = firewall.OpenIPv4Port(ctx, s.ProviderRef, s.AWSIdentity, result.Protocol, result.Port)
		}
		if err != nil {
			result.Error = err.Error()
		} else {
			accepted[idx] = true
		}
	}

	var verifyErr error
	verifyCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for {
		rules, verifyErr = firewall.FirewallRules(verifyCtx, s.ProviderRef, s.AWSIdentity)
		pending := false
		for _, idx := range requested {
			result := &results[idx]
			if result.Status != "" {
				continue
			}
			if coverage := lightsailIPv4Coverage(result.LightsailPort, rules); coverage != "" {
				result.Status, result.Error = coverage, ""
				if coverage == "open" {
					result.Status = "added"
				}
			} else if accepted[idx] {
				pending = true
			}
		}
		if !pending || verifyCtx.Err() != nil {
			break
		}
		select {
		case <-verifyCtx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	var failures []error
	for i := range results {
		result := &results[i]
		if result.Status != "" {
			continue
		}
		result.Status = "failed"
		if result.Error == "" {
			result.Error = "AWS بازشدن پورت را تأیید نکرد"
			if verifyErr != nil && !errors.Is(verifyErr, context.DeadlineExceeded) {
				result.Error = verifyErr.Error()
			}
		}
		failures = append(failures, fmt.Errorf("%d/%s: %s", result.Port, result.Protocol, result.Error))
	}
	return results, errors.Join(failures...)
}
