package connectionquality

import (
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	"microserver/internal/models"
)

const BucketSize = 5 * time.Minute

type Operator struct {
	ASN          uint       `json:"asn"`
	ISP          string     `json:"isp"`
	ProbeCount   int        `json:"probe_count"`
	OnlineProbes int        `json:"online_probes"`
	LastProbe    *time.Time `json:"last_probe,omitempty"`
}

type Passive struct {
	InboundKey string     `json:"inbound_key"`
	ASN        uint       `json:"asn"`
	Accepted   int64      `json:"accepted"`
	TCPAt      *time.Time `json:"tcp_at,omitempty"`
	TCPSamples int        `json:"tcp_samples"`
	Quality    string     `json:"quality"`
	RTTMs      float64    `json:"rtt_ms"`
	Kbps       float64    `json:"kbps"`
	RetransPct float64    `json:"retrans_pct"`
}

type Active struct {
	RouteID   uint       `json:"route_id"`
	ASN       uint       `json:"asn"`
	Passed    int        `json:"passed"`
	Failed    int        `json:"failed"`
	Unknown   int        `json:"unknown"`
	Status    string     `json:"status"`
	Reason    string     `json:"reason,omitempty"`
	LastTest  *time.Time `json:"last_test,omitempty"`
	LatencyMS int64      `json:"latency_ms,omitempty"`
	Pending   bool       `json:"pending"`
}

type CredentialState struct {
	Port       int    `json:"port"`
	Name       string `json:"name"`
	Configured bool   `json:"configured"`
}

type Report struct {
	Enabled     bool                     `json:"enabled"`
	Serving     bool                     `json:"serving"`
	RequestedAt *time.Time               `json:"requested_at,omitempty"`
	CollectedAt *time.Time               `json:"collected_at,omitempty"`
	Source      string                   `json:"source"`
	Operators   []Operator               `json:"operators"`
	Routes      []models.ConnectionRoute `json:"routes"`
	Credentials []CredentialState        `json:"credentials"`
	Passive     []Passive                `json:"passive"`
	Active      []Active                 `json:"active"`
}

type QualityPolicy struct {
	Enabled             bool
	MinSamples, MinKbps int
	MaxRetransPct       int
}

func (s Store) Report(server *models.Server, window time.Duration, now time.Time, policy QualityPolicy) (Report, error) {
	report := Report{
		Serving: Serving(server),
		Routes:  []models.ConnectionRoute{}, Operators: []Operator{},
		Passive: []Passive{}, Active: []Active{}, Credentials: []CredentialState{},
		Source: "waiting", CollectedAt: server.IPCollectAt,
	}
	switch {
	case server.IPCollectAt == nil:
	case strings.HasPrefix(server.IPCollectNote, "error:"):
		report.Source = "error"
	default:
		report.Source = "reading"
	}

	var monitor models.ConnectionMonitor
	if err := s.DB.Find(&monitor, server.ID).Error; err != nil {
		return report, err
	}
	report.Enabled, report.RequestedAt = monitor.Enabled, monitor.RequestedAt

	// Loading the report never reads the encrypted configuration column.
	if err := s.DB.Omit("config").Where("server_id = ? AND epoch = ? AND current", server.ID, Epoch(server)).
		Order("port, name, id").Find(&report.Routes).Error; err != nil {
		return report, err
	}
	var probes []models.ConnectionProbe
	if err := s.DB.Omit("token_hash").Order("asn, id").Find(&probes).Error; err != nil {
		return report, err
	}
	operators := map[uint]*Operator{}
	operator := func(asn uint, isp string) *Operator {
		op := operators[asn]
		if op == nil {
			op = &Operator{ASN: asn}
			operators[asn] = op
		}
		if op.ISP == "" {
			op.ISP = isp
		}
		return op
	}
	for _, p := range probes {
		op := operator(p.ASN, p.ISP)
		op.ProbeCount++
		if p.LastSeen != nil && now.Sub(*p.LastSeen) < ProbeFresh {
			op.OnlineProbes++
		}
		if p.LastSeen != nil && (op.LastProbe == nil || p.LastSeen.After(*op.LastProbe)) {
			op.LastProbe = p.LastSeen
		}
	}

	inbounds, routeIDs := reportCatalog(&report)
	if len(inbounds) > 0 {
		if err := s.addObservations(&report, server.ID, window, now, policy, operator, inbounds, routeIDs); err != nil {
			return report, err
		}
	}
	for _, op := range operators {
		report.Operators = append(report.Operators, *op)
	}
	sort.Slice(report.Operators, func(i, j int) bool { return report.Operators[i].ASN < report.Operators[j].ASN })
	return report, nil
}

func reportCatalog(report *Report) ([]string, []uint) {
	seen := map[string]bool{}
	seenPorts := map[int]bool{}
	var inbounds []string
	routeIDs := make([]uint, 0, len(report.Routes))
	for _, r := range report.Routes {
		if r.Issue == "" {
			routeIDs = append(routeIDs, r.ID)
		}
		if !seenPorts[r.Port] {
			report.Credentials = append(report.Credentials, CredentialState{Port: r.Port, Name: r.Name, Configured: r.Credential})
			seenPorts[r.Port] = true
		}
		if !seen[r.InboundKey] {
			inbounds = append(inbounds, r.InboundKey)
			seen[r.InboundKey] = true
		}
	}
	return inbounds, routeIDs
}

func (s Store) addObservations(report *Report, serverID uint, window time.Duration, now time.Time, policy QualityPolicy,
	operator func(uint, string) *Operator, inbounds []string, routeIDs []uint,
) error {
	start := now.Add(-window)
	var samples []models.ConnectionSample
	if err := s.DB.Raw(`
		SELECT g.inbound_key, g.asn, g.isp, g.accepted,
		       q.tcp_at, q.tcp_samples, q.rtt_ms, q.kbps, q.retrans_pct
		FROM (
		  SELECT inbound_key, asn, MAX(isp) AS isp, SUM(accepted) AS accepted,
		         MAX(CASE WHEN tcp_at >= ? THEN bucket END) AS tcp_bucket
		  FROM connection_samples
		  WHERE server_id = ? AND bucket >= ? AND inbound_key IN ?
		  GROUP BY inbound_key, asn
		) g
		LEFT JOIN connection_samples q ON q.server_id = ?
		 AND q.inbound_key = g.inbound_key AND q.asn = g.asn AND q.bucket = g.tcp_bucket`,
		start, serverID, start.Truncate(BucketSize), inbounds, serverID).Scan(&samples).Error; err != nil {
		return err
	}
	report.Passive = summarizeSamples(samples, policy)
	for _, row := range samples {
		operator(row.ASN, row.ISP)
	}
	if len(routeIDs) == 0 {
		return nil
	}
	recent := now.Add(-3 * testEvery)
	var tests []models.ConnectionTest
	if err := s.DB.Where("route_id IN ? AND created_at >= ?", routeIDs, earlier(start.Add(-leaseTime), recent)).
		Order("created_at DESC, id DESC").Find(&tests).Error; err != nil {
		return err
	}
	report.Active = summarizeTests(tests, start, recent, now)
	for _, row := range report.Active {
		operator(row.ASN, "")
	}
	return nil
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func summarizeSamples(rows []models.ConnectionSample, policy QualityPolicy) []Passive {
	out := make([]Passive, 0, len(rows))
	for _, r := range rows {
		p := Passive{InboundKey: r.InboundKey, ASN: r.ASN, Accepted: r.Accepted, Quality: "insufficient"}
		if r.TCPAt != nil && policy.Enabled {
			p.TCPAt, p.TCPSamples = r.TCPAt, r.TCPSamples
			if r.TCPSamples >= max(1, policy.MinSamples) {
				p.RTTMs, p.Kbps, p.RetransPct = r.RTTMs, r.Kbps, r.RetransPct
				p.Quality = "good"
				if (policy.MinKbps > 0 && r.Kbps < float64(policy.MinKbps)) ||
					(policy.MaxRetransPct > 0 && r.RetransPct > float64(policy.MaxRetransPct)) {
					p.Quality = "poor"
				}
			}
		}
		out = append(out, p)
	}
	return out
}

func summarizeTests(rows []models.ConnectionTest, start, recent, now time.Time) []Active {
	type key struct{ route, asn uint }
	type state struct {
		Active
		recent []string
	}
	groups := map[key]*state{}
	for _, r := range rows {
		k := key{r.RouteID, r.ASN}
		item := groups[k]
		if item == nil {
			item = &state{Active: Active{RouteID: r.RouteID, ASN: r.ASN, Status: Unknown}}
			groups[k] = item
		}
		at, outcome, reason := r.CompletedAt, r.Outcome, r.Reason
		if at == nil {
			if now.Before(r.ExpiresAt) {
				item.Pending = true
				continue
			}
			at, outcome, reason = &r.ExpiresAt, Unknown, "lease_expired"
		}
		if item.LastTest == nil {
			item.LastTest, item.LatencyMS = at, r.LatencyMS
		}
		if !at.Before(start) {
			switch outcome {
			case Passed:
				item.Passed++
			case Failed:
				item.Failed++
			default:
				item.Unknown++
			}
		}
		if !at.Before(recent) && len(item.recent) < 3 {
			if len(item.recent) == 0 {
				item.Reason = reason
			}
			item.recent = append(item.recent, outcome)
		}
	}
	out := make([]Active, 0, len(groups))
	for _, item := range groups {
		item.Status = verdict(item.recent)
		out = append(out, item.Active)
	}
	return out
}

func verdict(recent []string) string {
	if len(recent) == 0 || recent[0] == Unknown {
		return Unknown
	}
	if len(recent) > 1 && recent[0] == Failed && recent[1] == Failed {
		return Failed
	}
	for _, outcome := range recent[1:] {
		if outcome != Unknown && outcome != recent[0] {
			return "unstable"
		}
	}
	if recent[0] == Passed {
		return Passed
	}
	return Unknown
}

// HasRoute is used to validate an enrollment against the live catalog.
func (s Store) HasRoute(server *models.Server, port int) (bool, error) {
	var n int64
	err := s.DB.Model(&models.ConnectionRoute{}).Where("server_id = ? AND port = ? AND epoch = ? AND current",
		server.ID, port, Epoch(server)).Count(&n).Error
	return n != 0, err
}

func (s Store) CanRequest(server *models.Server) (bool, error) {
	if !Serving(server) {
		return false, nil
	}
	var n int64
	err := s.DB.Model(&models.ConnectionRoute{}).Where("server_id = ? AND epoch = ? AND current AND issue = '' AND config <> ''",
		server.ID, Epoch(server)).Count(&n).Error
	return n != 0, err
}

func (s Store) Probes() ([]models.ConnectionProbe, error) {
	probes := []models.ConnectionProbe{}
	err := s.DB.Omit("token_hash").Order("asn, id").Find(&probes).Error
	return probes, err
}

func PurgeServer(tx *gorm.DB, serverID uint) error {
	routes := tx.Model(&models.ConnectionRoute{}).Select("id").Where("server_id = ?", serverID)
	if err := tx.Where("route_id IN (?)", routes).Delete(&models.ConnectionTest{}).Error; err != nil {
		return err
	}
	for _, row := range []any{&models.ConnectionRoute{}, &models.ConnectionSample{}, &models.ConnectionCredential{}, &models.ConnectionMonitor{}} {
		if err := tx.Where("server_id = ?", serverID).Delete(row).Error; err != nil {
			return err
		}
	}
	return nil
}
