package orchestrator

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/destination"
	"microserver/internal/services/xui"
)

type adsOnlyTestRow struct {
	link, name, address, country string
	ads, active                  bool
}

type adsOnlyTestPanel struct {
	mu         sync.Mutex
	rows       map[int]adsOnlyTestRow
	failCreate bool
	failDelete bool
	bulkWrites int
	nextID     int
}

func (p *adsOnlyTestPanel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	const path = "/admin/v2ray"
	switch r.URL.Path {
	case "/login":
		http.SetCookie(w, &http.Cookie{Name: "admin_token", Value: "test"})
		return
	case path:
		fmt.Fprint(w, "<table><thead><tr><th></th><th>ID</th><th>نام</th><th>آدرس</th><th>Ads</th><th>فعال</th></tr></thead><tbody>")
		for id, row := range p.rows {
			if q := r.URL.Query().Get("q"); q != "" && q != row.name {
				continue
			}
			fmt.Fprintf(w, `<tr><td><input name="ids" value="%d"></td><td>%d</td><td>%s</td><td>%s</td><td>%t</td><td>%t</td></tr>`,
				id, id, html.EscapeString(row.name), row.address, row.ads, row.active)
		}
		fmt.Fprint(w, "</tbody></table>")
		return
	case path + "/new":
		if p.failCreate {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		p.nextID++
		p.store(p.nextID, r, true)
		http.Redirect(w, r, path, http.StatusFound)
		return
	case path + "/replace-address", path + "/bulk-active", path + "/bulk-delete":
		p.bulkWrites++
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, path+"/"), "/")
	if len(parts) != 2 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	id, _ := strconv.Atoi(parts[0])
	row, ok := p.rows[id]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch parts[1] {
	case "edit":
		if r.Method == http.MethodGet {
			checked := ""
			if row.ads {
				checked = "checked"
			}
			fmt.Fprintf(w, `<form action="%s"><input name="name" value="%s"><input name="address" value="%s"><input name="country" value="%s"><input type="checkbox" name="ads" %s><textarea name="link">%s</textarea></form>`,
				r.URL.Path, html.EscapeString(row.name), row.address, row.country, checked, html.EscapeString(row.link))
			return
		}
		p.store(id, r, row.active)
	case "active":
		row.active = r.FormValue("active") == "true"
		p.rows[id] = row
	case "delete":
		if p.failDelete {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		delete(p.rows, id)
	}
	http.Redirect(w, r, path, http.StatusFound)
}

func (p *adsOnlyTestPanel) store(id int, r *http.Request, active bool) {
	link := r.FormValue("link")
	end, name, _ := strings.Cut(link, "#")
	host := strings.SplitN(strings.SplitN(end, "@", 2)[1], ":", 2)[0]
	p.rows[id] = adsOnlyTestRow{link: link, name: name, address: host, country: r.FormValue("country"), ads: r.FormValue("ads") != "", active: active}
}

func adsOnlyTestSetup(t *testing.T, other bool) (*Orchestrator, *models.Server, *adsOnlyTestPanel) {
	t.Helper()
	o, prov, _, _, account, _ := setup(t)
	s := &models.Server{Name: "target", Country: "DE", ProviderAccountID: account.ID, ProviderRef: "test",
		IPv4: "192.0.2.11", UploadedIP: "192.0.2.11", Status: models.ServerActive, UploadedAt: timeNow(), UploadedInbounds: "1"}
	if err := o.DB.Create(s).Error; err != nil {
		t.Fatal(err)
	}
	const link = "vless://11111111-2222-4333-8444-555555555555@192.0.2.11:443?security=none&type=tcp#original"
	p := &adsOnlyTestPanel{rows: map[int]adsOnlyTestRow{1: {link: link, name: "original", address: s.IPv4, country: s.Country, active: true}}, nextID: 10}
	if other {
		p.rows[2] = adsOnlyTestRow{link: "vless://other@192.0.2.12:443#untouched", name: "untouched", address: "192.0.2.12", active: true}
	}
	// The fake provider should rotate to an address distinct from both rows.
	prov.nextIP = 20
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	o.Dests = func() []NamedDest {
		return []NamedDest{{ID: 1, Name: "fixture", Ads: []bool{false, true}, Destination: destination.NewVPNPanel(server.URL, "", "")}}
	}
	return o, s, p
}

func changeAdsOnly(t *testing.T, o *Orchestrator, id uint, enabled bool, expected string) {
	t.Helper()
	j, err := o.QueueServerAdsOnly(id, enabled, "test")
	if err != nil || j == nil {
		t.Fatalf("queue mode: %v, job %v", err, j)
	}
	if got := waitJob(t, o, j.ID); got.Status != expected {
		t.Fatalf("change returned %s, expected %s: %s", got.Status, expected, got.Error)
	}
}

func TestServerAdsOnlyPublishesFirstAndUpdatesOnlyAdsOnRotation(t *testing.T) {
	o, s, p := adsOnlyTestSetup(t, true)
	changeAdsOnly(t, o, s.ID, true, models.JobDone)
	p.mu.Lock()
	if len(p.rows) != 2 || p.rows[1].link != "" || !p.rows[11].ads || !p.rows[2].active {
		t.Fatalf("wrong result after enabling: %+v", p.rows)
	}
	p.mu.Unlock()
	rotate, err := o.Engine.Enqueue(KindRotate, &s.ID, RotateParams{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, o, rotate.ID); got.Status != models.JobDone {
		t.Fatal(got.Error)
	}
	got := reload(o, s.ID)
	p.mu.Lock()
	if p.rows[11].address != got.IPv4 || p.rows[11].address == s.IPv4 || !p.rows[11].ads || p.bulkWrites != 0 || !p.rows[2].active {
		t.Fatalf("rotation did not only update the ads record: %+v", p.rows)
	}
	p.mu.Unlock()
	changeAdsOnly(t, o, s.ID, false, models.JobDone)
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.rows) != 3 || !p.rows[12].active || p.rows[12].ads || p.rows[12].address != got.IPv4 || !p.rows[11].ads {
		t.Fatalf("normal publication was not restored on the current address: %+v", p.rows)
	}
}

func TestServerAdsOnlyProtectsLastOrdinaryConfigAndFailedAdsPublish(t *testing.T) {
	for _, tt := range []struct {
		name      string
		other     bool
		failWrite bool
	}{
		{name: "last ordinary"},
		{name: "ads write failed", other: true, failWrite: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o, s, p := adsOnlyTestSetup(t, tt.other)
			p.failCreate = tt.failWrite
			changeAdsOnly(t, o, s.ID, true, models.JobFailed)
			got := reload(o, s.ID)
			p.mu.Lock()
			defer p.mu.Unlock()
			if got.AdsOnly || got.AdsOnlyPending != enableAdsOnly || got.AdsOnlyError == "" || !p.rows[1].active || p.nextID != 10 {
				t.Fatalf("failed change must retain normal publication: server mode %v, error %q, rows %+v", got.AdsOnly, got.AdsOnlyError, p.rows)
			}
		})
	}
}

func TestServerAdsOnlyRetriesDeletionWithoutDuplicatingAds(t *testing.T) {
	o, s, p := adsOnlyTestSetup(t, true)
	p.failDelete = true
	changeAdsOnly(t, o, s.ID, true, models.JobFailed)
	p.mu.Lock()
	if !p.rows[1].active || !p.rows[11].ads || p.nextID != 11 {
		t.Fatalf("ads was not staged before cleanup: %+v", p.rows)
	}
	p.failDelete = false
	p.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := jobs.NewEngine(o.DB, 2)
	restarted := New(o.DB, o.Settings, o.Key, engine)
	restarted.Dests = o.Dests
	restarted.Register()
	if err := engine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	changeAdsOnly(t, restarted, s.ID, true, models.JobDone)
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.rows) != 2 || p.nextID != 11 || !p.rows[11].ads {
		t.Fatalf("retry was not idempotent: %+v", p.rows)
	}
}

func TestServerAdsOnlyIgnoresUnrelatedRowsWithDuplicateNames(t *testing.T) {
	o, s, p := adsOnlyTestSetup(t, true)
	p.rows[3] = adsOnlyTestRow{name: "untouched", address: "192.0.2.13", active: true}
	changeAdsOnly(t, o, s.ID, true, models.JobDone)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.rows[2].active || !p.rows[3].active {
		t.Fatal("unrelated duplicate rows were touched")
	}
}

func TestServerAdsOnlySerializesLastNormalCheck(t *testing.T) {
	o, first, panel := adsOnlyTestSetup(t, true)
	second := models.Server{Name: "other", ProviderAccountID: first.ProviderAccountID, IPv4: "192.0.2.12",
		UploadedIP: "192.0.2.12", Status: models.ServerActive, UploadedAt: timeNow(), UploadedInbounds: "1"}
	if err := o.DB.Create(&second).Error; err != nil {
		t.Fatal(err)
	}
	panel.mu.Lock()
	row := panel.rows[2]
	row.link = "vless://11111111-2222-4333-8444-555555555555@192.0.2.12:443?security=none&type=tcp#untouched"
	panel.rows[2] = row
	panel.mu.Unlock()
	var queued []*models.Job
	for _, id := range []uint{first.ID, second.ID} {
		j, err := o.QueueServerAdsOnly(id, true, "test")
		if err != nil || j == nil {
			t.Fatalf("queue mode: %v, job %v", err, j)
		}
		queued = append(queued, j)
	}
	var succeeded int
	for _, j := range queued {
		if result := waitJob(t, o, j.ID); result.Status == models.JobDone {
			succeeded++
		}
	}
	panel.mu.Lock()
	defer panel.mu.Unlock()
	normal := 0
	for _, row := range panel.rows {
		if row.active && !row.ads {
			normal++
		}
	}
	if succeeded != 1 || normal != 1 {
		t.Fatalf("parallel conversions must preserve one ordinary config: %d completed, %d ordinary rows", succeeded, normal)
	}
}

func TestServerAdsOnlyLightsailStaticIPRotationKeepsOrdinaryRows(t *testing.T) {
	o, _, _, s := setupLightsailIPs(t, true, true)
	if err := o.DB.Create(&models.InboundTemplate{
		Remark: "aws", Scope: InboundAWS, Port: 443, Protocol: "vless", Enabled: true, Upload: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	panel := &fakePanel{inbounds: []xui.Inbound{{
		ID: 1, Port: 443, Remark: "[ms] aws", Protocol: "vless", Enable: true,
		Settings:       `{"clients":[{"id":"11111111-2222-4333-8444-555555555555","email":"one"}]}`,
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}}}
	o.PanelFor = func(*models.Server, Remote) Panel { return panel }
	const old = "198.51.100.10"
	p := &adsOnlyTestPanel{rows: map[int]adsOnlyTestRow{
		1: {link: "vless://11111111-2222-4333-8444-555555555555@" + old + ":443#original", name: "original", address: old, active: true},
		2: {link: "vless://other@192.0.2.12:443#untouched", name: "untouched", address: "192.0.2.12", active: true},
	}, nextID: 10}
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	o.Dests = func() []NamedDest {
		return []NamedDest{{ID: 11, Name: "fixture", Ads: []bool{false, true}, Destination: destination.NewVPNPanel(server.URL, "", "")}}
	}
	changeAdsOnly(t, o, s.ID, true, models.JobDone)
	runLightsailJob(t, o, s, "rotate", "test", models.JobDone)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.rows[11].ads || !p.rows[11].active || p.rows[11].address != s.IPv4 || s.IPv4 == old ||
		!p.rows[2].active || p.rows[2].address != "192.0.2.12" || len(p.rows) != 2 || p.bulkWrites != 0 {
		t.Fatalf("unexpected Lightsail publication after rotation: %+v", p.rows)
	}
}
