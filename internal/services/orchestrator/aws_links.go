package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"microserver/internal/models"
	"microserver/internal/services/cleanip"
	"microserver/internal/services/linkgen"
	"microserver/internal/services/settings"
)

type awsConfigSet struct {
	direct, clean []linkgen.Link
	tests         []testLink
	warning       error
}

// AWSConfigLinks reads the current 3x-ui users, including inbounds that were
// added on the instance or whose template is not selected for publication.
func (o *Orchestrator) AWSConfigLinks(ctx context.Context, s *models.Server) (direct, clean []linkgen.Link, warning, err error) {
	remote, panel, err := o.RemoteFor(ctx, s)
	if err != nil {
		return nil, nil, nil, awsSSHError(err)
	}
	defer remote.Close()
	configs, err := o.awsConfigLinks(ctx, panel, s)
	if err == nil && s.AWSConfigNumbers != "" {
		err = o.nameAWSConfigLinks(s, &configs)
	}
	return configs.direct, configs.clean, configs.warning, err
}

func (o *Orchestrator) TestAWSConfigs(ctx context.Context, s *models.Server) ([]ConfigTest, error) {
	remote, panel, err := o.RemoteFor(ctx, s)
	if err != nil {
		return nil, awsSSHError(err)
	}
	defer remote.Close()
	configs, err := o.awsConfigLinks(ctx, panel, s)
	if err != nil {
		return nil, err
	}
	if s.AWSConfigNumbers != "" {
		if err := o.nameAWSConfigLinks(s, &configs); err != nil {
			return nil, err
		}
	}
	if len(configs.tests) == 0 {
		return nil, errors.Join(errors.New("این سرور کانفیگی برای تست ندارد"), configs.warning)
	}
	// Keep each generated Xray configuration within the remote shell's command size.
	var results []ConfigTest
	for batch := range slices.Chunk(configs.tests, 24) {
		rows, err := runConfigTests(ctx, remote, batch)
		if err != nil {
			return nil, err
		}
		results = append(results, rows...)
	}
	return results, nil
}

func (o *Orchestrator) awsConfigLinks(ctx context.Context, panel Panel, s *models.Server) (awsConfigSet, error) {
	var configs awsConfigSet
	inbounds, err := panel.ListInbounds(ctx)
	if err != nil {
		return configs, errors.New("خواندن کانفیگ‌ها از پنل 3x-ui ناموفق بود")
	}
	if LinkHost(s) == "" {
		return configs, errors.New("آدرس عمومی سرور AWS در دسترس نیست")
	}
	snapshot, err := LoadSnapshot(o.DB)
	if err != nil {
		return configs, err
	}
	snap := snapshot.For(s)
	byPort := make(map[int]models.InboundTemplate, len(snap.Inbounds))
	for _, t := range snap.Inbounds {
		byPort[t.Port] = t
	}
	var ips []models.CleanIP
	if s.CDNAddonID != 0 {
		ips = o.addonClean(s)
	} else if s.DNSProxied && s.Hostname != "" {
		ips, err = cleanip.Pick(o.DB, o.Settings.Int(settings.CleanIPPerLink))
		configs.warning = err
	}
	for _, in := range inbounds {
		if !in.Enable {
			continue
		}
		remark := strings.TrimPrefix(in.Remark, ManagedPrefix)
		t := byPort[in.Port]
		if remark != t.Remark || in.Protocol != t.Protocol || (in.NodeID != nil && *in.NodeID != 0) {
			t = models.InboundTemplate{}
		}
		t.Settings, t.StreamSettings = string(in.Settings), string(in.StreamSettings)
		addr, sni := snap.target(t, LinkHost(s))
		via := ViaDirect
		if (t.AddonID != 0 && t.Route == models.RouteCDN) || (t.AddonID == 0 && t.CDN && s.DNSProxied) {
			via = ViaCDN
		}
		if !configs.add(in.Port, in.Protocol, t, addr, sni, remark, via) {
			continue
		}
		cleanHost := ""
		if t.AddonID != 0 && t.CleanIPs && t.Route == models.RouteCDN {
			cleanHost = snap.CDNHost
		} else if t.AddonID == 0 && t.CDN && s.DNSProxied && s.CDNAddonID == 0 {
			cleanHost = s.Hostname
		}
		if cleanHost != "" {
			for _, ip := range ips {
				label := strings.Join(strings.Fields(remark+" "+ip.Operator+" "+ip.Address), " ")
				configs.add(in.Port, in.Protocol, t, ip.Address, cleanHost, label, ViaClean)
			}
		}
	}
	return configs, nil
}

func (c *awsConfigSet) add(port int, protocol string, t models.InboundTemplate, addr, sni, remark, via string) bool {
	links, err := linkgen.PanelLinksVia(protocol, t.Settings, t.StreamSettings, addr, sni, port, remark)
	if err != nil && via != ViaClean {
		c.warning = errors.Join(c.warning, fmt.Errorf("%s (%d): %w", remark, port, err))
	}
	if via == ViaClean {
		c.clean = append(c.clean, links...)
	} else {
		c.direct = append(c.direct, links...)
	}
	for _, link := range links {
		name := fmt.Sprintf("%s · %d", remark, port)
		if link.Email != "" {
			name += " · " + link.Email
		}
		c.tests = append(c.tests, testLink{name: name, url: link.URL, via: via, inbound: t.ID})
	}
	return len(links) != 0
}
