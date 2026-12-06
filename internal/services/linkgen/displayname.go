package linkgen

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
)

// WithDisplayName replaces the exported label, leaving connection fields intact.
func WithDisplayName(link, name string) (string, error) {
	var fields map[string]json.RawMessage
	var field, prefix string
	var raw []byte
	switch {
	case strings.HasPrefix(link, "{"):
		field, raw = "remarks", []byte(link)
	case strings.HasPrefix(link, "vmess://"):
		var err error
		prefix, field = "vmess://", "ps"
		raw, err = b64decode(strings.TrimPrefix(link, prefix))
		if err != nil {
			return "", err
		}
	default:
		return strings.SplitN(link, "#", 2)[0] + "#" + url.PathEscape(name), nil
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", err
	}
	fields[field], _ = json.Marshal(name)
	encoded, err := json.Marshal(fields)
	if prefix != "" {
		return prefix + base64.StdEncoding.EncodeToString(encoded), err
	}
	return string(encoded), err
}

type configEndpoint struct {
	protocol, address, credential string
	port                          int
}

func ConfigAddress(config string) (string, error) {
	if strings.HasPrefix(config, "{") {
		endpoint, err := jsonEndpoint(config)
		return endpoint.address, err
	}
	link, err := parseLink(config)
	if err != nil {
		return "", err
	}
	return link.address, nil
}

// ConfigSlot identifies the same client and route in a share link and in its
// rendered Xray JSON. The primary address can change without changing the slot.
func ConfigSlot(config string, primaryAddresses ...string) (string, int, error) {
	var endpoint configEndpoint
	if strings.HasPrefix(config, "{") {
		var err error
		endpoint, err = jsonEndpoint(config)
		if err != nil {
			return "", 0, err
		}
	} else {
		link, err := parseLink(config)
		if err != nil {
			return "", 0, err
		}
		endpoint = configEndpoint{link.protocol, link.address, firstNonEmpty(link.id, link.password), link.port}
	}
	if endpoint.port < 1 || endpoint.port > 65535 || endpoint.address == "" {
		return "", 0, errors.New("invalid config endpoint")
	}
	address := strings.ToLower(strings.TrimSuffix(endpoint.address, "."))
	for _, primary := range primaryAddresses {
		if strings.EqualFold(address, strings.TrimSuffix(primary, ".")) {
			address = ""
			break
		}
	}
	key := strings.Join([]string{endpoint.protocol, strconv.Itoa(endpoint.port), address, endpoint.credential}, "\x00")
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:]), endpoint.port, nil
}

func jsonEndpoint(config string) (configEndpoint, error) {
	var doc struct {
		Outbounds []struct {
			Protocol string `json:"protocol"`
			Settings struct {
				Address string `json:"address"`
				Port    int    `json:"port"`
				VNext   []struct {
					Address string                `json:"address"`
					Port    int                   `json:"port"`
					Users   []struct{ ID string } `json:"users"`
				} `json:"vnext"`
				Servers []struct {
					Address  string `json:"address"`
					Port     int    `json:"port"`
					Password string `json:"password"`
				} `json:"servers"`
			} `json:"settings"`
			Stream struct {
				Hysteria struct{ Auth string } `json:"hysteriaSettings"`
			} `json:"streamSettings"`
		} `json:"outbounds"`
	}
	if err := json.Unmarshal([]byte(config), &doc); err != nil {
		return configEndpoint{}, err
	}
	for _, outbound := range doc.Outbounds {
		s := outbound.Settings
		if len(s.VNext) != 0 && len(s.VNext[0].Users) != 0 {
			next := s.VNext[0]
			return configEndpoint{outbound.Protocol, next.Address, next.Users[0].ID, next.Port}, nil
		}
		if len(s.Servers) != 0 {
			server := s.Servers[0]
			return configEndpoint{outbound.Protocol, server.Address, firstNonEmpty(server.Password, outbound.Stream.Hysteria.Auth), server.Port}, nil
		}
		if s.Address != "" && s.Port != 0 {
			return configEndpoint{outbound.Protocol, s.Address, outbound.Stream.Hysteria.Auth, s.Port}, nil
		}
	}
	return configEndpoint{}, errors.New("missing config outbound")
}
