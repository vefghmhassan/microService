package connectionquality

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"microserver/internal/database"
	"microserver/internal/models"
	"microserver/internal/services/secret"
)

func setup(t *testing.T) (Store, *models.Server, time.Time) {
	t.Helper()
	if err := secret.Init(make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(filepath.Join(t.TempDir(), "quality.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	account := models.ProviderAccount{Name: "pilot provider", Type: "hetzner"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	s := &models.Server{Name: "pilot", ProviderAccountID: account.ID, Status: models.ServerActive, XUIPort: 2121, IPv4: "203.0.113.1"}
	if err := db.Create(s).Error; err != nil {
		t.Fatal(err)
	}
	return Store{DB: db}, s, time.Now().UTC().Truncate(time.Second)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func readyRoute(s *models.Server) models.ConnectionRoute {
	return models.ConnectionRoute{
		Epoch: Epoch(s), InboundKey: "inbound-a", Key: "direct", Version: Epoch(s), Name: "VLESS",
		Protocol: "vless", Port: 443, Destination: s.IPv4, Variant: "direct",
		Credential: true, Config: `[{"tag":"proxy","protocol":"vless","test":"scoped-fixture"}]`,
	}
}

func TestPilotTwoOperatorsAndAddressRotation(t *testing.T) {
	store, server, now := setup(t)
	must(t, store.SetCredential(server.ID, 443, "monitor@local"))
	credentials, err := store.Credentials(server.ID)
	must(t, err)
	must(t, store.SyncCatalog(server, credentials, []models.ConnectionRoute{readyRoute(server)}, false))
	must(t, store.SetEnabled(server.ID, true))
	a, token, err := store.CreateProbe(44244, "mobile-1")
	must(t, err)
	if got, err := store.Authenticate(token); err != nil || got.ID != a.ID {
		t.Fatalf("authenticate: %v", err)
	}
	b, _, err := store.CreateProbe(197207, "mobile-2")
	must(t, err)
	check := func(probe *models.ConnectionProbe, isp string, at time.Time, outcome string) {
		t.Helper()
		job, err := store.Poll(probe, isp, at)
		must(t, err)
		if job == nil || !json.Valid(job.Outbounds) || !ValidNonce(job.Nonce) {
			t.Fatal("the enrolled probe did not receive valid work")
		}
		expect := Result{ID: job.ID, Outcome: outcome}
		if outcome == Failed {
			expect.Reason = "tunnel"
		}
		other := a
		if probe.ID == a.ID {
			other = b
		}
		if err := store.Finish(other, expect, at.Add(time.Second)); !errors.Is(err, ErrLease) {
			t.Fatalf("another operator completed a lease: %v", err)
		}
		must(t, store.Finish(probe, expect, at.Add(time.Second)))
		// Submitting the same lease again must not duplicate a result.
		must(t, store.Finish(probe, expect, at.Add(2*time.Second)))
	}
	check(a, "ISP A", now, Passed)
	check(b, "ISP B", now, Failed)
	at := now.Add(time.Hour)
	check(a, "ISP A", at, Passed)
	check(b, "ISP B", at, Failed)
	bucket := at.Truncate(BucketSize)
	must(t, store.SaveSamples([]models.ConnectionSample{
		{ServerID: server.ID, InboundKey: "inbound-a", Bucket: bucket, ASN: a.ASN, ISP: "ISP A", Accepted: 21},
		{ServerID: server.ID, InboundKey: "inbound-a", Bucket: bucket, ASN: 0, Accepted: 5},
	}))
	must(t, store.SaveSamples([]models.ConnectionSample{
		{ServerID: server.ID, InboundKey: "inbound-a", Bucket: bucket, ASN: a.ASN, ISP: "ISP A", Accepted: 1,
			TCPAt: &at, TCPSamples: 3, RTTMs: 44, Kbps: 950, RetransPct: 2},
	}))
	must(t, store.SaveSamples([]models.ConnectionSample{
		{ServerID: server.ID, InboundKey: "inbound-a", Bucket: bucket, ASN: a.ASN, Accepted: 1},
	}))
	report, err := store.Report(server, 24*time.Hour, at.Add(time.Minute), QualityPolicy{Enabled: true, MinSamples: 3, MinKbps: 500})
	must(t, err)
	if len(report.Routes) != 1 || len(report.Active) != 2 || len(report.Passive) != 2 || len(report.Operators) != 3 {
		t.Fatalf("unexpected matrix size: %+v", report)
	}
	for _, r := range report.Active {
		if r.ASN == a.ASN && (r.Status != Passed || r.Passed != 2) || r.ASN == b.ASN && (r.Status != Failed || r.Failed != 2) {
			t.Fatalf("wrong operator verdict: %+v", r)
		}
	}
	for _, r := range report.Passive {
		if r.ASN == a.ASN && (r.Accepted != 23 || r.RTTMs != 44 || r.Quality != "good") {
			t.Fatalf("passive counters or TCP snapshot lost: %+v", r)
		}
	}
	encoded, err := json.Marshal(report)
	must(t, err)
	if strings.Contains(string(encoded), "scoped-fixture") || strings.Contains(string(encoded), "monitor@local") || strings.Contains(string(encoded), token) {
		t.Fatal("report contains probe credentials")
	}

	oldRoute := report.Routes[0].ID
	server.IPv4 = "203.0.113.2"
	server.IPSince = &at
	must(t, store.DB.Model(server).Select("ipv4", "ip_since").Updates(server).Error)
	report, err = store.Report(server, 24*time.Hour, at, QualityPolicy{})
	must(t, err)
	if len(report.Routes) != 0 || len(report.Active) != 0 || len(report.Passive) != 0 {
		t.Fatal("the previous address is still in the report")
	}
	work, err := store.Poll(b, "ISP B", at.Add(2*time.Hour))
	must(t, err)
	if work != nil {
		t.Fatal("the obsolete route was leased")
	}
	newRoute := readyRoute(server)
	newRoute.InboundKey = "inbound-b"
	must(t, store.SyncCatalog(server, credentials, []models.ConnectionRoute{newRoute}, false))
	report, err = store.Report(server, 24*time.Hour, at, QualityPolicy{})
	must(t, err)
	if len(report.Routes) != 1 || report.Routes[0].ID == oldRoute || len(report.Active) != 0 || len(report.Passive) != 0 {
		t.Fatal("observations were reused after rotation")
	}
}

func TestLeasePerOperatorManualRequestAndExpiry(t *testing.T) {
	store, server, now := setup(t)
	must(t, store.SyncCatalog(server, map[int]string{}, []models.ConnectionRoute{readyRoute(server)}, false))
	a, _, err := store.CreateProbe(1, "one")
	must(t, err)
	b, _, err := store.CreateProbe(1, "two")
	must(t, err)
	job, err := store.Poll(a, "ISP", now)
	must(t, err)
	if job != nil {
		t.Fatal("a node outside the pilot was scheduled")
	}
	must(t, store.Request(server.ID, now))
	if err := store.Request(server.ID, now.Add(time.Second)); !errors.Is(err, ErrCooldown) {
		t.Fatalf("manual cooldown: %v", err)
	}
	var wg sync.WaitGroup
	jobs := make(chan uint, 2)
	for _, probe := range []*models.ConnectionProbe{a, b} {
		wg.Go(func() {
			work, err := store.Poll(probe, "ISP", now)
			if err != nil {
				t.Error(err)
			}
			if work != nil {
				jobs <- work.ID
			}
		})
	}
	wg.Wait()
	if len(jobs) != 1 {
		t.Fatalf("expected one lease, got %d", len(jobs))
	}

	expiry := now.Add(2 * time.Minute)
	must(t, store.Prune(expiry))
	report, err := store.Report(server, time.Hour, expiry, QualityPolicy{})
	must(t, err)
	if len(report.Active) != 1 || report.Active[0].Status != Unknown || report.Active[0].Unknown != 1 ||
		report.Active[0].Reason != "lease_expired" || report.Active[0].Pending {
		t.Fatalf("expired lease reported as a connection failure: %+v", report.Active)
	}
	must(t, store.SetCredential(server.ID, 443, "other-client"))
	ok, err := store.CanRequest(server)
	must(t, err)
	if ok {
		t.Fatal("the old account can be dispatched after a credential change")
	}
	must(t, store.Prune(now.Add(8*24*time.Hour)))
	report, err = store.Report(server, Retention, now.Add(8*24*time.Hour), QualityPolicy{})
	must(t, err)
	if len(report.Active) != 0 {
		t.Fatal("expired history was not pruned")
	}
}
