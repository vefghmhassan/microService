package orchestrator

import (
	"encoding/json"
	"net/netip"
	"strings"

	"microserver/internal/models"
)

func (b qualityRouteBuilder) panelJSON(raw string, server *models.Server, mainHost string, inboundProxied bool) (models.ConnectionRoute, bool, bool) {
	var cfg struct {
		Outbounds []map[string]any
	}
	if json.Unmarshal([]byte(raw), &cfg) != nil {
		return models.ConnectionRoute{}, false, false
	}
	byTag := make(map[string]map[string]any, len(cfg.Outbounds))
	for _, out := range cfg.Outbounds {
		byTag[qualityString(out, "tag")] = out
	}
	primary := byTag["proxy"]
	if primary == nil || qualityString(primary, "protocol") != b.route.Protocol {
		return models.ConnectionRoute{}, false, false
	}
	settings := qualityObject(primary, "settings")
	stream := qualityObject(primary, "streamSettings")
	peer := qualityOutboundPeer(b.route.Protocol, settings)
	host := firstNonEmpty(qualityString(peer, "address"), qualityString(settings, "address"))
	if host == "" {
		return models.ConnectionRoute{}, false, false
	}

	isIP := false
	if _, err := netip.ParseAddr(host); err == nil {
		isIP = true
	}
	proxied := host == server.CDNHostname || server.DNSProxied && host == server.Hostname
	// Clean edges can be a hostname or an IP. SNI uses the proxied hostname
	// so Cloudflare still selects the origin of this server.
	sni := qualityString(qualityObject(stream, "tlsSettings"), "serverName")
	cdnName := server.CDNHostname
	if cdnName == "" && server.DNSProxied {
		cdnName = server.Hostname
	}
	clean := cdnName != "" && sni == cdnName && host != cdnName && host != mainHost &&
		host != server.IPv4 && host != server.IPv6
	proxied = proxied || clean || inboundProxied && !isIP
	variant := qualityVariant(host, proxied, clean)
	helpers, supported := qualityDependencies(primary, byTag)
	if len(helpers) != 0 {
		variant += "+fragment"
	}

	// Use the production recipe only to identify the variant. No Xray account
	// credentials are copied out of it. Only the separately enrolled one is
	// inserted into a single-user outbound.
	safe, patched := qualityPatchCredential(primary, b.login)
	detail, _ := json.Marshal([]any{safe, helpers})
	var outbounds []map[string]any
	if supported && patched {
		outbounds = append([]map[string]any{primary}, helpers...)
	}
	return b.build(host, variant+"+panel_json", string(detail), outbounds), proxied, true
}

func qualityObject(v map[string]any, key string) map[string]any {
	o, _ := v[key].(map[string]any)
	return o
}

func qualityString(v map[string]any, key string) string {
	s, _ := v[key].(string)
	return s
}

func qualityOne(v map[string]any, k string) map[string]any {
	a, _ := v[k].([]any)
	if len(a) != 1 {
		return nil
	}
	o, _ := a[0].(map[string]any)
	return o
}

func qualityOutboundPeer(protocol string, settings map[string]any) map[string]any {
	switch protocol {
	case "vless", "vmess":
		return qualityOne(settings, "vnext")
	case "trojan", "shadowsocks":
		return qualityOne(settings, "servers")
	case "hysteria":
		return settings
	}
	return nil
}

// Panel-generated JSON may use either sockopt.dialerProxy or proxySettings
// to delegate to a freedom outbound. Keep only the corresponding helper
// chain. A secondary proxy could carry an unrelated account or mask a failure.
func qualityDependencies(primary map[string]any, byTag map[string]map[string]any) ([]map[string]any, bool) {
	var helpers []map[string]any
	seen := map[string]bool{"proxy": true}
	for next := qualityDialer(primary); next != ""; next = qualityDialer(byTag[next]) {
		h := byTag[next]
		if seen[next] || qualityString(h, "protocol") != "freedom" ||
			qualityObject(qualityObject(h, "settings"), "fragment") == nil &&
				qualityObject(qualityObject(h, "settings"), "fragmentation") == nil {
			return helpers, false
		}
		seen[next] = true
		helpers = append(helpers, h)
	}
	return helpers, true
}

func qualityDialer(out map[string]any) string {
	return firstNonEmpty(
		qualityString(qualityObject(qualityObject(out, "streamSettings"), "sockopt"), "dialerProxy"),
		qualityString(qualityObject(out, "proxySettings"), "tag"),
	)
}

// qualityPatchCredential returns public fingerprint material and mutates the
// JSON template only when its credential shape matches the designated account.
func qualityPatchCredential(primary, login map[string]any) (json.RawMessage, bool) {
	protocol := qualityString(primary, "protocol")
	cfg := qualityObject(primary, "settings")
	fromSettings := qualityObject(login, "settings")
	to, from := qualityOutboundPeer(protocol, cfg), qualityOutboundPeer(protocol, fromSettings)
	var key string
	compatible := true
	switch protocol {
	case "vless", "vmess":
		to, from = qualityOne(to, "users"), qualityOne(from, "users")
		key = "id"
		if protocol == "vless" {
			compatible = qualityString(to, "flow") == qualityString(from, "flow")
		}
	case "trojan", "shadowsocks":
		key = "password"
		if protocol == "shadowsocks" {
			compatible = strings.EqualFold(qualityString(to, "method"), qualityString(from, "method"))
		}
	case "hysteria":
		key = "auth"
		to = qualityObject(qualityObject(primary, "streamSettings"), "hysteriaSettings")
		from = qualityObject(qualityObject(login, "streamSettings"), "hysteriaSettings")
	}
	if to == nil || key == "" {
		return nil, false
	}
	// Erase the original identity before creating either the fingerprint or
	// the payload. Older panel templates sometimes include an email as well.
	delete(to, key)
	delete(to, "email")
	public, _ := json.Marshal(primary)
	cred := qualityString(from, key)
	if !compatible || cred == "" {
		return public, false
	}
	to[key] = cred
	return public, true
}
