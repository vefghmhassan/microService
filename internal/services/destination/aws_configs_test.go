package destination

import (
	"context"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestAWSConfigRenameUsesExistingDestinationForms(t *testing.T) {
	const firstLink = "vless://shared@192.0.2.10:443?security=none&type=tcp#aws-1-812d"
	const secondLink = "vless://shared@192.0.2.20:443?security=none&type=tcp#aws-1-812d"
	name, raw, tags := "old-1", firstLink, "was:old"
	linkWrites, manualWrites := 0, 0
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			http.SetCookie(w, &http.Cookie{Name: "admin_token", Value: "test-token"})
			w.WriteHeader(http.StatusFound)
		case "/admin/v2ray":
			fmt.Fprintf(w, `<table><thead><tr><th>ID</th><th>Name</th><th>Address</th><th>Ads</th><th>Active</th></tr></thead><tbody>
			<tr><td><input name="ids" value="1">1</td><td>%s</td><td>192.0.2.10</td><td>-</td><td>inactive</td></tr>
			<tr><td><input name="ids" value="2">2</td><td>other-1</td><td>192.0.2.20</td><td>-</td><td>active</td></tr>
			</tbody></table>`, html.EscapeString(name))
		case "/admin/v2ray/1/edit":
			if r.Method == http.MethodGet {
				fmt.Fprintf(w, `<form action="/admin/v2ray/1/edit"><input name="name" value="%s"><input name="address" value="192.0.2.10">
				<input name="port" value="443"><select name="protocol"><option selected>vless</option></select><input name="tags" value="%s">
				<input name="ads" type="checkbox"><input name="country" value="DE"><textarea name="link">%s</textarea></form>`,
					html.EscapeString(name), html.EscapeString(tags), html.EscapeString(raw))
				return
			}
			if r.FormValue("country") != "DE" || r.FormValue("ads") != "" {
				http.Error(w, "unexpected metadata", 400)
				return
			}
			if r.FormValue("mode") == "manual" {
				manualWrites++
				tags = r.FormValue("tags")
			} else {
				linkWrites++
				raw = r.FormValue("link")
				u, err := url.Parse(raw)
				if err != nil {
					http.Error(w, "bad link", 400)
					return
				}
				name, tags = u.Fragment, ""
			}
			http.Redirect(w, r, "/admin/v2ray", http.StatusFound)
		default:
			t.Errorf("unexpected destination request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer panel.Close()
	client := NewVPNPanel(panel.URL, "fixture", "fixture")
	ctx := context.Background()
	request := AWSConfigsRequest{Preview: true, RequireMatch: true, Configs: []AWSConfig{{Key: "one", Name: "Frankfurt-01-1", Link: firstLink}}}
	ids, err := client.ApplyAWSConfigs(ctx, request)
	if err != nil || ids["one"] != 1 || linkWrites != 0 {
		t.Fatalf("preview: ids=%v writes=%d error=%v", ids, linkWrites, err)
	}
	missingAds := request
	missingAds.Ads, missingAds.AllowMissingMode = true, true
	if got, err := client.ApplyAWSConfigs(ctx, missingAds); err != nil || len(got) != 0 {
		t.Fatalf("optional Ads mode matched %v: %v", got, err)
	}
	missingAds.Preview, missingAds.AllowMissingMode, missingAds.ExpectedIDs = false, false, ids
	if _, err := client.ApplyAWSConfigs(ctx, missingAds); err == nil {
		t.Fatal("an absent Ads record was silently accepted during apply")
	}
	optionalNormal := request
	optionalNormal.AllowMissingMode = true
	optionalNormal.Configs = []AWSConfig{{Key: "one", Name: "Frankfurt-01-1", Link: strings.Replace(firstLink, "shared", "other-client", 1)}}
	if _, err := client.ApplyAWSConfigs(ctx, optionalNormal); err == nil || !strings.Contains(err.Error(), "#1 vless/443") {
		t.Fatalf("an existing record with a different connection was ignored: %v", err)
	}
	for _, tc := range []struct {
		name, link, reason string
		ads                bool
	}{
		{"address", strings.Replace(firstLink, "192.0.2.10", "192.0.2.30", 1), "رکوردی با آدرس‌های مورد انتظار پیدا نشد", false},
		{"publication mode", firstLink, "#1 نوع انتشار متفاوت است", true},
		{"client", strings.Replace(firstLink, "shared", "sensitive-fixture-id", 1), "#1 vless/443، اطلاعات کاربر یا مسیر متفاوت است", false},
		{"settings", strings.Replace(firstLink, "type=tcp", "type=xhttp", 1), "#1 vless/443، تنظیمات اتصال متفاوت است", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := request
			probe.Ads = tc.ads
			probe.Configs = []AWSConfig{{Key: "one", Name: "Frankfurt-01-1", Link: tc.link}}
			_, err := client.ApplyAWSConfigs(ctx, probe)
			if err == nil || !strings.Contains(err.Error(), tc.reason) || !strings.Contains(err.Error(), "از 2 رکورد مقصد") {
				t.Fatalf("unexpected no-match diagnostic: %v", err)
			}
			for _, secret := range []string{"vless://", "sensitive-fixture-id", "shared@", "security=none", "aws-1-812d"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatal("diagnostic exposed connection data")
				}
			}
		})
	}
	request.Configs[0].Name = "other-1"
	if _, err := client.ApplyAWSConfigs(ctx, request); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("conflicting name preview: %v", err)
	}
	request.Configs[0].Name = "Frankfurt-01-1"
	request.Preview, request.ExpectedIDs = false, map[string]uint{"one": 2}
	if _, err := client.ApplyAWSConfigs(ctx, request); err == nil || linkWrites != 0 {
		t.Fatalf("stale preview allowed a write: %v", err)
	}
	request.ExpectedIDs = ids
	for i := 0; i < 2; i++ {
		got, err := client.ApplyAWSConfigs(ctx, request)
		if err != nil || got["one"] != 1 {
			t.Fatalf("edit: ids=%v error=%v", got, err)
		}
	}
	if linkWrites != 1 || manualWrites != 1 || tags != "was:old" || name != "Frankfurt-01-1" || !strings.HasSuffix(raw, "#"+name) {
		t.Fatalf("rename was not idempotent or lost metadata: writes=%d/%d name=%s tags=%s", linkWrites, manualWrites, name, tags)
	}
	left, err := awsConnectionSignature(raw, request)
	right, err2 := awsConnectionSignature(secondLink, request)
	if err != nil || err2 != nil || left == right {
		t.Fatal("configs on separate servers compared equal")
	}
}

func TestAWSConfigRenameRetainsCopies(t *testing.T) {
	const live = "vless://fixture@192.0.2.10:443?security=none&type=tcp#original"
	const old = "vless://fixture@192.0.2.5:443?type=tcp&security=none#older"
	const unrelated = "vless://fixture@192.0.2.20:443?security=none&type=tcp#other"
	type row struct {
		id                 uint
		name, raw, address string
		active             bool
		writes             int
	}
	rows := []row{{2, "older", old, "192.0.2.5", true, 0}, {4, "original", live, "192.0.2.10", true, 0},
		{7, "repeat-upload", live, "192.0.2.10", false, 0}, {9, "other-server", unrelated, "192.0.2.20", true, 0}}
	var mu sync.Mutex
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/login":
			http.SetCookie(w, &http.Cookie{Name: "admin_token", Value: "test-token"})
			w.WriteHeader(http.StatusFound)
		case "/admin/v2ray":
			fmt.Fprint(w, `<table><thead><tr><th>ID</th><th>Name</th><th>Address</th><th>Ads</th><th>Active</th></tr></thead><tbody>`)
			for _, row := range rows {
				fmt.Fprintf(w, `<tr><td><input name="ids" value="%d">%d</td><td>%s</td><td>%s</td><td>-</td><td>%t</td></tr>`,
					row.id, row.id, html.EscapeString(row.name), row.address, row.active)
			}
			fmt.Fprint(w, `</tbody></table>`)
		default:
			for i := range rows {
				row := &rows[i]
				path := fmt.Sprintf("/admin/v2ray/%d/edit", row.id)
				if r.URL.Path != path {
					continue
				}
				if r.Method == http.MethodGet {
					fmt.Fprintf(w, `<form action="%s"><input name="name" value="%s"><input name="address" value="%s"><input name="port" value="443"><input name="protocol" value="vless"><textarea name="link">%s</textarea></form>`,
						path, html.EscapeString(row.name), row.address, html.EscapeString(row.raw))
					return
				}
				row.raw = r.FormValue("link")
				u, err := url.Parse(row.raw)
				if err != nil {
					http.Error(w, "bad link", http.StatusBadRequest)
					return
				}
				row.name, row.address = u.Fragment, u.Hostname()
				row.writes++
				http.Redirect(w, r, "/admin/v2ray", http.StatusFound)
				return
			}
			t.Errorf("unexpected destination request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer panel.Close()
	client := NewVPNPanel(panel.URL, "fixture", "fixture")
	ctx := context.Background()
	req := AWSConfigsRequest{Preview: true, RequireMatch: true, CurrentAddress: "192.0.2.10", PreviousAddress: "192.0.2.5",
		Configs: []AWSConfig{{Key: "one", Name: "US-sm2-2", Link: live}}}
	wantIDs := map[string]uint{"one": 4, "one/duplicate/2": 2, "one/duplicate/7": 7}
	matched, err := client.ApplyAWSConfigs(ctx, req)
	if err != nil || !maps.Equal(matched, wantIDs) {
		t.Fatalf("preview matched %v: %v", matched, err)
	}
	req.Preview, req.ExpectedIDs = false, matched
	for i := 0; i < 2; i++ {
		got, err := client.ApplyAWSConfigs(ctx, req)
		if err != nil || !maps.Equal(got, wantIDs) {
			t.Fatalf("rename matched %v: %v", got, err)
		}
	}
	req.Create, req.ExpectedIDs = true, nil
	if got, err := client.ApplyAWSConfigs(ctx, req); err != nil || !maps.Equal(got, wantIDs) {
		t.Fatalf("upload matched %v: %v", got, err)
	}

	req.Configs = append(req.Configs, AWSConfig{Key: "two", Name: "US-sm2-3", Link: live})
	if _, err := client.ApplyAWSConfigs(ctx, req); err == nil || !strings.Contains(err.Error(), "US-sm2-2") || !strings.Contains(err.Error(), "US-sm2-3") {
		t.Fatalf("ambiguous source allowed a change: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	wantRows := []row{{2, "US-sm2-2-2", strings.Replace(old, "#older", "#US-sm2-2-2", 1), "192.0.2.5", true, 1},
		{4, "US-sm2-2", strings.Replace(live, "#original", "#US-sm2-2", 1), "192.0.2.10", true, 1},
		{7, "US-sm2-2-7", strings.Replace(live, "#original", "#US-sm2-2-7", 1), "192.0.2.10", false, 1},
		{9, "other-server", unrelated, "192.0.2.20", true, 0}}
	for i, want := range wantRows {
		if rows[i] != want {
			t.Errorf("row %d: name=%q address=%q writes=%d, want name=%q address=%q writes=%d", want.id,
				rows[i].name, rows[i].address, rows[i].writes, want.name, want.address, want.writes)
		}
	}
}
