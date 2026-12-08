package destination

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"microserver/internal/services/linkgen"
)

func (v *VPNPanel) ListPanelConfigs(ctx context.Context) ([]PanelConfig, error) {
	catalog, err := v.loadConfigCatalog(ctx, false)
	if err != nil {
		return nil, err
	}
	rows := make([]PanelConfig, 0, len(catalog.byID))
	for _, row := range catalog.byID {
		if row.Address == "" {
			return nil, errors.New("vpn-pannel config list is missing a config address")
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b PanelConfig) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return rows, nil
}

// ConfigUsesRouteHost matches a CDN route's configured TLS or transport host.
func ConfigUsesRouteHost(link, host string) bool {
	link = strings.TrimSpace(link)
	if strings.HasPrefix(link, "{") {
		var config struct {
			Outbounds []map[string]any `json:"outbounds"`
		}
		if err := json.Unmarshal([]byte(link), &config); err != nil {
			return false
		}
		return slices.ContainsFunc(config.Outbounds, func(out map[string]any) bool {
			return outboundUsesHost(out, host)
		})
	}
	out, _, _, err := linkgen.OutboundFromLink(link, "", linkgen.JSONOptions{})
	return err == nil && outboundUsesHost(out, host)
}

func outboundUsesHost(out map[string]any, host string) bool {
	stream, _ := out["streamSettings"].(map[string]any)
	for _, field := range []struct{ settings, key string }{
		{"tlsSettings", "serverName"}, {"realitySettings", "serverName"}, {"wsSettings", "host"},
		{"httpupgradeSettings", "host"}, {"xhttpSettings", "host"}, {"grpcSettings", "authority"},
	} {
		settings, _ := stream[field.settings].(map[string]any)
		value, _ := settings[field.key].(string)
		if strings.EqualFold(strings.TrimSuffix(value, "."), strings.TrimSuffix(host, ".")) {
			return true
		}
	}
	ws, _ := stream["wsSettings"].(map[string]any)
	headers, _ := ws["headers"].(map[string]any)
	for k, v := range headers {
		if s, ok := v.(string); ok && strings.EqualFold(k, "host") && strings.EqualFold(s, host) {
			return true
		}
	}
	return false
}
