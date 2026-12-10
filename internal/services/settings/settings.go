// Package settings is the typed view of the key/value settings table.
package settings

import (
	"strconv"
	"strings"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"microserver/internal/models"
	"microserver/internal/services/secret"
)

// Keys. Every key the UI may edit is listed in Defaults.
const (
	XUIVersion    = "xui.version"
	XUIInstallURL = "xui.install_url"
	XUIPublic     = "xui.public_panel"
	// On servers with Cloudflare SSL the 3x-ui panel and its subscription
	// sit on two of Cloudflare's HTTPS ports, kept free of inbounds.
	XUICFPanelPort    = "xui.cf_panel_port"
	XUICFSubPort      = "xui.cf_sub_port"
	XrayVersion       = "xray.version"
	CheckSources      = "check.sources"
	CheckMinOK        = "check.min_ok"
	CheckMinASN       = "check.min_asn"
	CheckPreInstall   = "check.pre_install_port"
	CheckIntervalMin  = "check.interval_min"
	GlobalpingToken   = "check.globalping_token"
	GlobalpingLimit   = "check.globalping_limit"
	AtlasKey          = "check.atlas_key"
	CheckHostCCKey    = "check.checkhostcc_key"
	AtlasLimit        = "check.atlas_limit"
	RotateMaxAttempts = "rotate.max_attempts"
	RotateKeepOld     = "rotate.keep_filtered_ip"
	RotateV6InPrefix  = "rotate.v6_in_prefix"
	RotateRetryHours  = "rotate.retry_kept_after_hours"
	// IPBanHours: a filtered or swapped-away IP is not taken again for this
	// many hours (0 turns bans off).
	IPBanHours = "ip.ban_hours"
	// ClientIPDays: how many days of client addresses (GeoIP report) are
	// kept. Each day keeps one row per server, address and user.
	ClientIPDays = "ip.retention_days"
	// ServerDeleteDelayMin: "remove from panels, delete later" waits this long.
	ServerDeleteDelayMin = "server.delete_delay_min"
	AutoRotate           = "rotate.auto"
	RotateFallback       = "rotate.fallback_location"
	AutoMaxPerLoc        = "auto.max_per_location"
	TrafficLimitGB       = "traffic.limit_gb"
	TrafficAuto          = "traffic.auto_replace"
	WatchLowUsage        = "watch.low_usage"
	WatchMinutes         = "watch.minutes"
	WatchMinMB           = "watch.min_mb"
	// WatchOnlinePct: warn when online users after the window are below this
	// percent of those before the change (0 = off).
	WatchOnlinePct = "watch.online_pct"
	// WatchMinOnline: warn when a server with no "before" has fewer online (0 = off).
	WatchMinOnline   = "watch.min_online"
	StatsIntervalMin = "stats.interval_min"
	// Connection quality read from the kernel (ss -ti) of real user
	// connections during stats collection; no test traffic.
	QualityEnabled    = "quality.enabled"
	QualityAlert      = "quality.alert"
	QualityMinKbps    = "quality.min_kbps"
	QualityMaxRetrans = "quality.max_retrans_pct"
	QualityMinConns   = "quality.min_conns"
	QualityBadRounds  = "quality.bad_rounds"
	// IdleRetryHours: an inbound that smart configs and modes left out for
	// being idle is put back for one try after this long (0 = never).
	IdleRetryHours   = "idle.retry_hours"
	VPNPanelURL      = "vpnpannel.url"
	VPNPanelEmail    = "vpnpannel.email"
	VPNPanelPassword = "vpnpannel.password"
	VPNPanelAds      = "vpnpannel.ads"
	VPNPanelAuto     = "vpnpannel.auto_upload"
	TelegramToken    = "telegram.token"
	TelegramChatIDs  = "telegram.chat_ids"
	TelegramProxy    = "telegram.proxy"
	TelegramNotify   = "telegram.notify"
	GeoIPCityURL     = "geoip.city_url"
	GeoIPASNURL      = "geoip.asn_url"
	AcmeStaging      = "acme.staging"
	CleanIPOperators = "cleanip.operators"
	CleanIPInterval  = "cleanip.interval_hours"
	CleanIPPerLink   = "cleanip.per_link"
	SubEnabled       = "sub.enabled"
	SubToken         = "sub.token"
	// Scheduled backup sent to the Telegram chats.
	BackupTelegram = "backup.telegram"
	BackupInterval = "backup.interval_hours"
	BackupHistory  = "backup.history"
	BackupPassword = "backup.password"
	BackupLastAt   = "backup.last_at"
	// Days of jobs and checks kept (0 = forever).
	HistoryKeepDays = "history.keep_days"
	SyncJobsPaused  = "jobs.sync_paused"
	// The server that runs the master 3x-ui panel nodes are registered on
	// (0 = none), and the name of the client every node inbound carries.
	NodeMasterID = "node.master_server_id"
	NodeClient   = "node.client"
	NodeSubID    = "node.sub_id"
	// NodeOnly keeps only balancer and smart configs in vpn-pannel: the
	// servers' own configs are not uploaded.
	NodeOnly = "node.only"
	// NodeModesSeeded is set once the built-in balancer modes were made.
	NodeModesSeeded = "node.modes_seeded"
	// Contact for the Let's Encrypt account of IP certificates (optional).
	AcmeIPEmail = "acme.ip_email"
)

var Defaults = map[string]string{
	XUIVersion:       "v3.7.0",
	XUIInstallURL:    "https://raw.githubusercontent.com/mhsanaei/3x-ui/master/install.sh",
	XUIPublic:        "true",
	XUICFPanelPort:   "8443",
	XUICFSubPort:     "2096",
	XrayVersion:      "",
	CheckSources:     "checkhost,globalping",
	CheckMinOK:       "2",
	CheckMinASN:      "2",
	CheckPreInstall:  "22",
	CheckIntervalMin: "30",
	GlobalpingToken:  "",
	GlobalpingLimit:  "8",
	// RIPE Atlas has Iranian probes with IPv6; add "atlas" to check.sources.
	AtlasKey:             "",
	CheckHostCCKey:       "",
	AtlasLimit:           "8",
	RotateMaxAttempts:    "5",
	RotateKeepOld:        "false",
	RotateV6InPrefix:     "true",
	RotateRetryHours:     "24",
	IPBanHours:           "10",
	ClientIPDays:         "7",
	ServerDeleteDelayMin: "10",
	AutoRotate:           "false",
	RotateFallback:       "true",
	AutoMaxPerLoc:        "5",
	TrafficLimitGB:       "0",
	TrafficAuto:          "false",
	WatchLowUsage:        "false",
	WatchMinutes:         "30",
	WatchMinMB:           "1024",
	WatchOnlinePct:       "50",
	WatchMinOnline:       "0",
	StatsIntervalMin:     "5",
	QualityEnabled:       "true",
	QualityAlert:         "false",
	QualityMinKbps:       "500",
	QualityMaxRetrans:    "10",
	QualityMinConns:      "3",
	QualityBadRounds:     "3",
	IdleRetryHours:       "6",
	VPNPanelURL:          "",
	VPNPanelEmail:        "",
	VPNPanelPassword:     "",
	VPNPanelAds:          "false",
	VPNPanelAuto:         "true",
	TelegramToken:        "",
	TelegramChatIDs:      "",
	TelegramProxy:        "",
	TelegramNotify:       "true",
	// Empty: DB-IP Lite of the current month.
	GeoIPCityURL: "",
	GeoIPASNURL:  "",
	// Let's Encrypt's staging CA: untrusted certificates, no rate limits.
	AcmeStaging: "false",
	// Operators taken from the built-in clean-IP list (empty: all).
	CleanIPOperators: "MCI,MTN",
	CleanIPInterval:  "6",
	// How many clean IPs a proxied server's CDN links are built with.
	CleanIPPerLink: "5",
	// The all-servers subscription at /sub/<token>.
	SubEnabled:     "false",
	SubToken:       "",
	BackupTelegram: "false",
	BackupInterval: "24",
	BackupHistory:  "true",
	// Empty: the file is sent unencrypted.
	BackupPassword: "",
	// RFC 3339 time of the last scheduled backup (written by the panel).
	BackupLastAt: "",
	// Older jobs, job logs, checks and probes are deleted.
	HistoryKeepDays: "14",
	SyncJobsPaused:  "false",
	NodeMasterID:    "0",
	NodeClient:      "ms-auto",
	NodeSubID:       "",
	NodeOnly:        "false",
	NodeModesSeeded: "false",
	AcmeIPEmail:     "",
}

// Secret keys are encrypted in the table and masked when listed.
var Secret = map[string]bool{
	GlobalpingToken:  true,
	AtlasKey:         true,
	CheckHostCCKey:   true,
	VPNPanelPassword: true,
	TelegramToken:    true,
	BackupPassword:   true,
}

const Mask = "••••••"

type Store struct {
	db        *gorm.DB
	mu        sync.RWMutex
	cache     map[string]string
	listeners []func(changed []string)
}

func New(db *gorm.DB) (*Store, error) {
	s := &Store{db: db, cache: map[string]string{}}
	var rows []models.Setting
	if err := db.Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		v := r.Value
		if Secret[r.Key] {
			plain, err := secret.Decrypt(v)
			if err != nil {
				return nil, err
			}
			v = plain
		}
		s.cache[r.Key] = v
	}
	return s, nil
}

// OnChange registers a callback run after Set with the keys that changed.
func (s *Store) OnChange(f func(changed []string)) {
	s.mu.Lock()
	s.listeners = append(s.listeners, f)
	s.mu.Unlock()
}

func (s *Store) Get(key string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if v, ok := s.cache[key]; ok {
		return v
	}
	return Defaults[key]
}

func (s *Store) Int(key string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s.Get(key)))
	if err != nil {
		n, _ = strconv.Atoi(Defaults[key])
	}
	return n
}

func (s *Store) Bool(key string) bool {
	return strings.EqualFold(strings.TrimSpace(s.Get(key)), "true")
}

func (s *Store) List(key string) []string {
	var out []string
	for _, p := range strings.Split(s.Get(key), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Public returns every known key with secrets masked (empty stays empty so the
// UI can tell "not set" from "set").
func (s *Store) Public() map[string]string {
	out := map[string]string{}
	for k := range Defaults {
		v := s.Get(k)
		if Secret[k] && v != "" {
			v = Mask
		}
		out[k] = v
	}
	return out
}

// Set writes known keys. A secret sent back as the mask is left unchanged, and
// unlike vpn-pannel an empty value is a real value: it clears the setting.
func (s *Store) Set(values map[string]string) error {
	var changed []string
	err := s.db.Transaction(func(tx *gorm.DB) error {
		for k, v := range values {
			if _, known := Defaults[k]; !known {
				continue
			}
			if Secret[k] && v == Mask {
				continue
			}
			v = strings.TrimSpace(v)
			stored := v
			if Secret[k] {
				enc, err := secret.Encrypt(v)
				if err != nil {
					return err
				}
				stored = enc
			}
			row := models.Setting{Key: k, Value: stored}
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
				return err
			}
			if s.Get(k) != v {
				changed = append(changed, k)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	for k, v := range values {
		if _, known := Defaults[k]; !known || (Secret[k] && v == Mask) {
			continue
		}
		s.cache[k] = strings.TrimSpace(v)
	}
	listeners := append([]func([]string){}, s.listeners...)
	s.mu.Unlock()
	if len(changed) > 0 {
		for _, f := range listeners {
			f(changed)
		}
	}
	return nil
}
