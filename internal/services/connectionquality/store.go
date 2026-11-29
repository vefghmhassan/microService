// Package connectionquality stores per-network observations and leases tests to
// operator probes. Neither SSH nor Xray runs in the HTTP handlers.
package connectionquality

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"microserver/internal/models"
)

const (
	ProbePath  = "/api/v1/connection-probes"
	Passed     = "passed"
	Failed     = "failed"
	Unknown    = "unknown"
	Retention  = 7 * 24 * time.Hour
	ProbeFresh = 3 * time.Minute

	leaseTime = 90 * time.Second
	testEvery = time.Hour
)

var (
	ErrUnauthorized = errors.New("invalid probe token")
	ErrLease        = errors.New("test does not belong to this probe")
	ErrCooldown     = errors.New("a test was requested less than a minute ago")
)

type Store struct{ DB *gorm.DB }

func Digest(values ...string) string {
	b, _ := json.Marshal(values)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Epoch changes immediately when the panel rotates an address or applies a
// different setup, even if the next collection round hasn't happened yet.
func Epoch(s *models.Server) string {
	data, _ := json.Marshal([]any{
		s.IPv4, s.IPv6, s.IPFamily, s.IPRef, s.Hostname, s.CDNHostname,
		s.DNSProxied, s.CDNAddonID, s.AppliedHash, s.AddonHash, s.XrayVersion,
		s.ProviderRef, s.IPSince, s.SSL,
	})
	return Digest(string(data))
}

func Serving(s *models.Server) bool {
	return s.Role != models.RoleMaster && s.XUIPort > 0 &&
		(s.Status == models.ServerActive || s.Status == models.ServerFiltered)
}

func (s Store) Credentials(serverID uint) (map[int]string, error) {
	return readCredentials(s.DB, serverID)
}

func readCredentials(db *gorm.DB, serverID uint) (map[int]string, error) {
	var rows []models.ConnectionCredential
	if err := db.Where("server_id = ?", serverID).Find(&rows).Error; err != nil {
		return nil, err
	}
	result := make(map[int]string, len(rows))
	for _, row := range rows {
		result[row.Port] = row.Email
	}
	return result, nil
}

func (s Store) SetCredential(serverID uint, port int, email string) error {
	return s.DB.Transaction(func(db *gorm.DB) error {
		creds, err := readCredentials(db, serverID)
		if err != nil || creds[port] == email {
			return err
		}
		row := models.ConnectionCredential{ServerID: serverID, Port: port, Email: email}
		if email == "" {
			err = db.Delete(&row).Error
		} else {
			err = db.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "server_id"}, {Name: "port"}},
				DoUpdates: clause.AssignmentColumns([]string{"email"}),
			}).Create(&row).Error
		}
		if err != nil {
			return err
		}
		issue := "credential_pending"
		if email == "" {
			issue = "no_credential"
		}
		return db.Model(&models.ConnectionRoute{}).Where("server_id = ? AND port = ? AND current", serverID, port).
			Updates(map[string]any{"config": "", "issue": issue, "credential": email != "", "version": ""}).Error
	})
}

// SyncCatalog replaces the visible inventory in one transaction. Retired
// variants lose their credentials immediately. A route that comes back uses a
// new ID, even if its previous configuration was identical.
func (s Store) SyncCatalog(server *models.Server, creds map[int]string, routes []models.ConnectionRoute, keepPanelJSON bool) error {
	return s.DB.Transaction(func(db *gorm.DB) error {
		var latest models.Server
		if err := db.First(&latest, server.ID).Error; err != nil {
			return err
		}
		if !Serving(&latest) || Epoch(&latest) != Epoch(server) {
			return nil
		}
		nowCreds, err := readCredentials(db, server.ID)
		if err != nil || !maps.Equal(nowCreds, creds) {
			return err
		}
		var current []models.ConnectionRoute
		if err := db.Select("id", "key", "version", "name", "epoch", "variant").Where("server_id = ? AND current", server.ID).Find(&current).Error; err != nil {
			return err
		}
		byKey := make(map[string]models.ConnectionRoute, len(current))
		for _, r := range current {
			byKey[r.Key] = r
		}
		var retire []uint
		for i := range routes {
			r := &routes[i]
			prev, found := byKey[r.Key]
			delete(byKey, r.Key)
			if found && prev.Version == r.Version {
				if prev.Name != r.Name {
					if err := db.Model(&models.ConnectionRoute{}).Where("id = ?", prev.ID).
						Update("name", r.Name).Error; err != nil {
						return err
					}
				}
				continue
			}
			if found {
				retire = append(retire, prev.ID)
			}
			r.ServerID, r.Current = server.ID, true
			if err := db.Create(r).Error; err != nil {
				return err
			}
		}
		for _, r := range byKey {
			if !keepPanelJSON || r.Epoch != Epoch(server) || !strings.HasSuffix(r.Variant, "+panel_json") {
				retire = append(retire, r.ID)
			}
		}
		if len(retire) == 0 {
			return nil
		}
		return db.Model(&models.ConnectionRoute{}).Where("id IN ?", retire).
			Updates(map[string]any{"current": false, "config": ""}).Error
	})
}

func (s Store) SaveSamples(samples []models.ConnectionSample) error {
	if len(samples) == 0 {
		return nil
	}
	return s.DB.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "server_id"}, {Name: "inbound_key"}, {Name: "asn"}, {Name: "bucket"}},
		DoUpdates: clause.Assignments(map[string]any{
			"isp":         gorm.Expr("CASE WHEN excluded.isp = '' THEN connection_samples.isp ELSE excluded.isp END"),
			"accepted":    gorm.Expr("connection_samples.accepted + excluded.accepted"),
			"tcp_at":      gorm.Expr("COALESCE(excluded.tcp_at, connection_samples.tcp_at)"),
			"tcp_samples": gorm.Expr("CASE WHEN excluded.tcp_at IS NULL THEN connection_samples.tcp_samples ELSE excluded.tcp_samples END"),
			"rtt_ms":      gorm.Expr("CASE WHEN excluded.tcp_at IS NULL THEN connection_samples.rtt_ms ELSE excluded.rtt_ms END"),
			"kbps":        gorm.Expr("CASE WHEN excluded.tcp_at IS NULL THEN connection_samples.kbps ELSE excluded.kbps END"),
			"retrans_pct": gorm.Expr("CASE WHEN excluded.tcp_at IS NULL THEN connection_samples.retrans_pct ELSE excluded.retrans_pct END"),
		}),
	}).CreateInBatches(samples, 100).Error
}

func (s Store) CreateProbe(asn uint, name string) (*models.ConnectionProbe, string, error) {
	token, err := randomHex()
	if err != nil {
		return nil, "", err
	}
	p := &models.ConnectionProbe{ASN: asn, Name: name, TokenHash: Digest(token)}
	if err := s.DB.Create(p).Error; err != nil {
		return nil, "", err
	}
	return p, token, nil
}

func randomHex() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func ValidNonce(v string) bool {
	if len(v) != 64 {
		return false
	}
	_, err := hex.DecodeString(v)
	return err == nil && v == strings.ToLower(v)
}

func (s Store) Authenticate(token string) (*models.ConnectionProbe, error) {
	if !ValidNonce(token) {
		return nil, ErrUnauthorized
	}
	var p models.ConnectionProbe
	err := s.DB.Where("token_hash = ?", Digest(token)).First(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrUnauthorized
	}
	return &p, err
}

func (s Store) DeleteProbe(id uint) error {
	return s.DB.Transaction(func(db *gorm.DB) error {
		if err := db.Delete(&models.ConnectionProbe{}, id).Error; err != nil {
			return err
		}
		now := time.Now().UTC()
		return db.Model(&models.ConnectionTest{}).Where("probe_id = ? AND completed_at IS NULL", id).
			Updates(map[string]any{"outcome": Unknown, "reason": "probe_revoked", "completed_at": now}).Error
	})
}

func (s Store) SetEnabled(serverID uint, enabled bool) error {
	row := models.ConnectionMonitor{ServerID: serverID, Enabled: enabled}
	return s.DB.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "server_id"}}, DoUpdates: clause.AssignmentColumns([]string{"enabled"}),
	}).Create(&row).Error
}

func (s Store) Request(serverID uint, now time.Time) error {
	return s.DB.Transaction(func(db *gorm.DB) error {
		var mon models.ConnectionMonitor
		if err := db.Find(&mon, serverID).Error; err != nil {
			return err
		}
		if mon.RequestedAt != nil && now.Sub(*mon.RequestedAt) < time.Minute {
			return ErrCooldown
		}
		row := models.ConnectionMonitor{ServerID: serverID, RequestedAt: &now}
		return db.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "server_id"}}, DoUpdates: clause.AssignmentColumns([]string{"requested_at"}),
		}).Create(&row).Error
	})
}

type Work struct {
	ID        uint            `json:"id"`
	Nonce     string          `json:"nonce"`
	Outbounds json.RawMessage `json:"outbounds"`
}

// Poll claims at most one test. The writer transaction makes the route/ASN
// lease exclusive across concurrent probes, including manual requests.
func (s Store) Poll(probe *models.ConnectionProbe, isp string, now time.Time) (*Work, error) {
	var work *Work
	err := s.DB.Transaction(func(db *gorm.DB) error {
		if err := db.First(&models.ConnectionProbe{}, probe.ID).Error; err != nil {
			return err
		}
		if err := db.Model(probe).Updates(map[string]any{"last_seen": now, "isp": isp}).Error; err != nil {
			return err
		}
		var leased int64
		if err := db.Model(&models.ConnectionTest{}).Where("probe_id = ? AND completed_at IS NULL AND expires_at > ?", probe.ID, now).Count(&leased).Error; err != nil || leased > 0 {
			return err
		}

		var routes []models.ConnectionRoute
		if err := db.Raw(`
			SELECT r.id, r.server_id, r.epoch
			FROM connection_routes r
			JOIN connection_monitors m ON m.server_id = r.server_id
			JOIN servers n ON n.id = r.server_id
			LEFT JOIN connection_tests t ON t.id = (
				SELECT id FROM connection_tests
				WHERE route_id = r.id AND asn = ?
				ORDER BY created_at DESC, id DESC LIMIT 1
			)
			WHERE r.current AND r.issue = '' AND r.config <> ''
			  AND n.status IN ? AND n.role <> ? AND n.xui_port > 0
			  AND (t.completed_at IS NOT NULL OR t.expires_at IS NULL OR t.expires_at <= ?)
			  AND ((m.requested_at > ? AND (t.created_at IS NULL OR t.created_at < m.requested_at))
			    OR (m.enabled AND (t.created_at IS NULL OR t.created_at <= ?)))
			ORDER BY (m.requested_at > ? AND (t.created_at IS NULL OR t.created_at < m.requested_at)) DESC,
			         t.created_at, r.id`,
			probe.ASN, []string{models.ServerActive, models.ServerFiltered}, models.RoleMaster,
			now, now.Add(-testEvery), now.Add(-testEvery), now.Add(-testEvery)).Scan(&routes).Error; err != nil {
			return err
		}
		epochs := make(map[uint]string)
		for _, candidate := range routes {
			epoch, ok := epochs[candidate.ServerID]
			if !ok {
				var node models.Server
				if err := db.First(&node, candidate.ServerID).Error; err != nil {
					return err
				}
				epoch = Epoch(&node)
				epochs[candidate.ServerID] = epoch
			}
			if candidate.Epoch != epoch {
				continue
			}
			var route models.ConnectionRoute
			if err := db.Select("config").First(&route, candidate.ID).Error; err != nil {
				return err
			}
			nonce, err := randomHex()
			if err != nil {
				return err
			}
			test := models.ConnectionTest{RouteID: candidate.ID, ASN: probe.ASN, ProbeID: probe.ID, CreatedAt: now, ExpiresAt: now.Add(leaseTime)}
			if err := db.Create(&test).Error; err != nil {
				return err
			}
			work = &Work{ID: test.ID, Nonce: nonce, Outbounds: json.RawMessage(route.Config)}
			break
		}
		return nil
	})
	return work, err
}

type Result struct {
	ID        uint   `json:"id"`
	Outcome   string `json:"outcome"`
	Reason    string `json:"reason,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
}

func (r Result) Valid() bool {
	if r.ID == 0 || r.LatencyMS < 0 || r.LatencyMS > leaseTime.Milliseconds() {
		return false
	}
	switch r.Outcome {
	case Passed:
		return r.Reason == ""
	case Failed:
		return r.Reason == "tunnel"
	case Unknown:
		return r.Reason == "runner" || r.Reason == "verifier"
	}
	return false
}

func (s Store) Finish(probe *models.ConnectionProbe, r Result, now time.Time) error {
	return s.DB.Transaction(func(db *gorm.DB) error {
		var test models.ConnectionTest
		if err := db.Where("probe_id = ? AND asn = ?", probe.ID, probe.ASN).First(&test, r.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrLease
			}
			return err
		}
		if test.CompletedAt != nil {
			return nil
		}
		if !now.Before(test.ExpiresAt) {
			r.Outcome, r.Reason, r.LatencyMS = Unknown, "lease_expired", 0
		}
		return db.Model(&test).Updates(map[string]any{
			"outcome": r.Outcome, "reason": r.Reason, "latency_ms": r.LatencyMS, "completed_at": now,
		}).Error
	})
}

func (s Store) Prune(now time.Time) error {
	cutoff := now.UTC().Add(-Retention)
	return s.DB.Transaction(func(db *gorm.DB) error {
		deleted := db.Model(&models.Server{}).Select("id").Where("status = ?", models.ServerDeleted)
		if err := db.Model(&models.ConnectionRoute{}).Where("server_id IN (?) AND current", deleted).
			Updates(map[string]any{"current": false, "config": ""}).Error; err != nil {
			return err
		}
		for _, row := range []any{&models.ConnectionCredential{}, &models.ConnectionMonitor{}} {
			if err := db.Where("server_id IN (?)", deleted).Delete(row).Error; err != nil {
				return err
			}
		}
		if err := db.Model(&models.ConnectionTest{}).Where("completed_at IS NULL AND expires_at <= ?", now).
			Updates(map[string]any{"outcome": Unknown, "reason": "lease_expired", "completed_at": gorm.Expr("expires_at")}).Error; err != nil {
			return err
		}
		if err := db.Where("created_at < ?", cutoff).Delete(&models.ConnectionTest{}).Error; err != nil {
			return err
		}
		if err := db.Where("bucket < ?", cutoff).Delete(&models.ConnectionSample{}).Error; err != nil {
			return err
		}
		return db.Where("NOT current AND updated_at < ?", cutoff).Delete(&models.ConnectionRoute{}).Error
	})
}
