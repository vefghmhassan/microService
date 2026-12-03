package destination

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type legacyTestPanel struct {
	mu           sync.Mutex
	nodes        map[uint]fakeNode
	nextID       uint
	writes       int
	noSave       bool
	noBatch      bool
	noActivation bool
	noDelID      uint
}

func (p *legacyTestPanel) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.URL.Path == "/login" {
		http.SetCookie(w, &http.Cookie{Name: "admin_token", Value: "jwt"})
		return
	}
	if r.Header.Get("Authorization") != "Bearer jwt" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_ = r.ParseForm()
	path := r.URL.Path
	switch path {
	case "/admin/v2ray/managed-ads":
		http.NotFound(w, r)
		return
	case "/admin/v2ray":
		p.list(w, r)
		return
	case "/admin/v2ray/batch-delete":
		if p.noBatch {
			http.NotFound(w, r)
			return
		}
		for _, raw := range r.Form["ids"] {
			id, _ := strconv.Atoi(raw)
			p.delete(w, r, uint(id))
		}
		http.Redirect(w, r, "/admin/v2ray", http.StatusFound)
		return
	case "/admin/v2ray/new":
		p.nextID++
		p.save(w, r, fakeNode{ID: p.nextID, Active: true})
		return
	}
	parts := strings.Split(strings.TrimPrefix(path, "/admin/v2ray/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	id, _ := strconv.Atoi(parts[0])
	node, found := p.nodes[uint(id)]
	if !found {
		http.NotFound(w, r)
		return
	}
	switch parts[1] {
	case "edit":
		if r.Method == http.MethodPost {
			p.save(w, r, node)
			return
		}
		checked := ""
		if node.Ads {
			checked = "checked"
		}
		fmt.Fprintf(w, `<form action="%s"><input name="name" value="%s"><input name="country" value="%s"><input name="link" value="%s"><input name="ads" %s></form>`,
			path, html.EscapeString(node.Name), node.Country, html.EscapeString(node.Raw), checked)
	case "active":
		if p.noActivation {
			http.NotFound(w, r)
			return
		}
		node.Active = r.Form.Get("active") == "true"
		p.nodes[node.ID] = node
		p.writes++
		http.Redirect(w, r, "/admin/v2ray", http.StatusFound)
	case "delete":
		if p.delete(w, r, node.ID) {
			http.Redirect(w, r, "/admin/v2ray", http.StatusFound)
		}
	default:
		http.NotFound(w, r)
	}
}

func (p *legacyTestPanel) list(w http.ResponseWriter, r *http.Request) {
	var ids []uint
	for id := range p.nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	start := min(max(page-1, 0)*2, len(ids))
	end := min(start+2, len(ids))
	fmt.Fprint(w, `<table><thead><tr><th></th><th>ID</th><th>نام</th><th>آدرس</th><th>Ads</th><th>فعال</th></tr></thead><tbody>`)
	for _, id := range ids[start:end] {
		n := p.nodes[id]
		fmt.Fprintf(w, `<tr><td><input type="checkbox" name="ids" value="%d"></td><td>%d</td><td>%s</td><td>192.0.2.1</td><td>%t</td><td>%t</td></tr>`,
			id, id, html.EscapeString(n.Name), n.Ads, n.Active)
	}
	fmt.Fprint(w, "</tbody></table>")
	if end < len(ids) {
		fmt.Fprintf(w, `<a href="/admin/v2ray?sort=oldest&amp;page=%d">بعدی</a>`, page+1)
	}
}

func (p *legacyTestPanel) delete(w http.ResponseWriter, r *http.Request, id uint) bool {
	if p.noDelID == id {
		http.NotFound(w, r)
		return false
	}
	delete(p.nodes, id)
	p.writes++
	return true
}

func (p *legacyTestPanel) save(w http.ResponseWriter, r *http.Request, node fakeNode) {
	if !p.noSave {
		raw := r.Form.Get("link")
		name := remarks(raw)
		if u, err := url.Parse(raw); err == nil && u.IsAbs() {
			name = u.Fragment
		}
		node.Name, node.Raw, node.Country, node.Ads = name, raw, r.Form.Get("country"), r.Form.Get("ads") == "on"
		p.nodes[node.ID] = node
		p.writes++
	}
	http.Redirect(w, r, "/admin/v2ray", http.StatusFound)
}

const legacyTestLink = "vless://11111111-2222-4333-8444-555555555555@192.0.2.1:443?security=none#generated"

func TestLegacyAdsReconcilesPaginatedCatalog(t *testing.T) {
	normal := fakeNode{ID: 1, Name: "normal", Raw: legacyTestLink, Active: true}
	panel := &legacyTestPanel{
		nodes: map[uint]fakeNode{
			1: normal,
			2: {ID: 2, Name: "old manual", Ads: true, Active: true},
			3: {ID: 3, Name: "chosen", Ads: true, Active: false, Raw: "old link"},
			4: {ID: 4, Name: "old inactive", Ads: true},
		},
		nextID: 4, noBatch: true, noDelID: 2,
	}
	server := httptest.NewServer(http.HandlerFunc(panel.serve))
	defer server.Close()
	v := NewVPNPanel(server.URL, "", "")
	ctx := context.Background()
	if _, err := v.ManagedAdsStatus(ctx); !errors.Is(err, ErrManagedAdsUnavailable) {
		t.Fatalf("expected missing API, got %v", err)
	}
	request := ManagedAdsRequest{Enabled: true, Replace: true, Configs: []ManagedAdsConfig{
		{Name: "chosen", Country: "de", Link: legacyTestLink},
		{Name: "smart-ads", Country: "de", Link: `{"remarks":"old","outbounds":[{"protocol":"vless"}]}`},
	}}
	preview, err := v.ReconcileLegacyAds(ctx, request, true)
	if err != nil || preview.Configs != 2 || preview.Remove != 2 || panel.writes != 0 {
		t.Fatalf("preview %+v: %v", preview, err)
	}
	result, err := v.ReconcileLegacyAds(ctx, request, false)
	if err != nil || result.Configs != 2 || result.Remove != 2 {
		t.Fatalf("apply %+v: %v", result, err)
	}
	if panel.nodes[1] != normal || panel.nodes[2].Active || panel.nodes[3].Raw != strings.Replace(legacyTestLink, "#generated", "#chosen", 1) ||
		!panel.nodes[3].Active || panel.nodes[4].ID != 0 || panel.nodes[5].Name != "smart-ads" {
		t.Fatalf("wrong destination state: %+v", panel.nodes)
	}
	writes := panel.writes
	result, err = v.ReconcileLegacyAds(ctx, request, false)
	if err != nil || result.Remove != 0 || panel.writes != writes {
		t.Fatalf("repeat was not idempotent: %+v %v", result, err)
	}
}

func TestLegacyAdsVerifiesEditBeforeCleanup(t *testing.T) {
	panel := &legacyTestPanel{
		nodes: map[uint]fakeNode{
			1: {ID: 1, Name: "old", Ads: true, Active: true},
			2: {ID: 2, Name: "chosen", Ads: true, Active: true, Raw: "old link"},
			3: {ID: 3, Name: "normal", Active: true},
		},
		nextID: 3, noSave: true,
	}
	server := httptest.NewServer(http.HandlerFunc(panel.serve))
	defer server.Close()
	v := NewVPNPanel(server.URL, "", "")
	request := ManagedAdsRequest{Enabled: true, Replace: true, Configs: []ManagedAdsConfig{{Name: "chosen", Link: legacyTestLink}}}
	if _, err := v.ReconcileLegacyAds(context.Background(), request, false); err == nil || !strings.Contains(err.Error(), "did not save") {
		t.Fatalf("silently rejected edit should fail: %v", err)
	}
	if !panel.nodes[1].Active || panel.writes != 0 {
		t.Fatalf("previous ads lost after a failed upload: %+v", panel.nodes)
	}
	request.Configs[0].Name = "normal"
	if _, err := v.ReconcileLegacyAds(context.Background(), request, false); err == nil || !strings.Contains(err.Error(), "normal config") {
		t.Fatalf("expected normal name collision, got %v", err)
	}
}

func TestLegacyAdsCanReplaceInactiveWithoutActivationRoute(t *testing.T) {
	panel := &legacyTestPanel{
		nodes:  map[uint]fakeNode{1: {ID: 1, Name: "chosen", Ads: true, Raw: "old link"}},
		nextID: 1, noActivation: true,
	}
	server := httptest.NewServer(http.HandlerFunc(panel.serve))
	defer server.Close()
	v := NewVPNPanel(server.URL, "", "")
	request := ManagedAdsRequest{Enabled: true, Replace: true, Configs: []ManagedAdsConfig{{Name: "chosen", Link: legacyTestLink}}}
	if _, err := v.ReconcileLegacyAds(context.Background(), request, false); err != nil {
		t.Fatal(err)
	}
	if len(panel.nodes) != 1 || !panel.nodes[2].Ads || !panel.nodes[2].Active || panel.nodes[2].Name != "chosen" {
		t.Fatalf("inactive ads were not replaced: %+v", panel.nodes)
	}
}
