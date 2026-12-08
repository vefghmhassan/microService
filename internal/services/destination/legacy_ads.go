package destination

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// PanelConfig describes a row in the destination admin catalog.
type PanelConfig struct {
	PanelNode
	Ads     bool
	Address string
}

type legacyAdsRow = PanelConfig

type legacyAdsCatalog struct {
	byName map[string]legacyAdsRow
	byID   map[uint]legacyAdsRow
}

func (v *VPNPanel) ReconcileLegacyAds(ctx context.Context, in ManagedAdsRequest, preview bool) (ManagedAdsResult, error) {
	out := ManagedAdsResult{Enabled: in.Enabled}
	if !in.Replace {
		return out, nil
	}
	catalog, err := v.loadLegacyAdsCatalog(ctx)
	if err != nil {
		return out, err
	}
	want := make(map[string]ManagedAdsConfig, len(in.Configs))
	for _, config := range in.Configs {
		if _, exists := want[config.Name]; exists || strings.TrimSpace(config.Name) == "" {
			return out, fmt.Errorf("invalid or duplicate ads name %q", config.Name)
		}
		if row, exists := catalog.byName[config.Name]; exists && !row.Ads {
			return out, fmt.Errorf("ads name %q is used by a normal config", config.Name)
		}
		link, err := legacyAdsLink(config.Link, config.Name)
		if err != nil {
			return out, fmt.Errorf("ads config %q: %w", config.Name, err)
		}
		config.Link = link
		config.Country = strings.ToUpper(strings.TrimSpace(config.Country))
		want[config.Name] = config
	}
	out.Configs = len(want)
	if preview {
		out.Remove = len(catalog.unwantedAds(want, false))
		return out, nil
	}

	// Populate and verify the replacement before removing the old catalog.
	// A failed upload must not leave a previously working panel empty.
	var written []ManagedAdsConfig
	for _, config := range in.Configs {
		config = want[config.Name]
		changed, err := v.putLegacyAd(ctx, catalog.byName[config.Name], config)
		if err != nil {
			return out, fmt.Errorf("save ads config %q: %w", config.Name, err)
		}
		if changed {
			written = append(written, config)
		}
	}
	if len(want) != 0 {
		catalog, err = v.loadLegacyAdsCatalog(ctx)
		if err != nil {
			return out, err
		}
		if err := catalog.checkWanted(want); err != nil {
			return out, err
		}
		for _, config := range written {
			matches, err := v.legacyAdMatches(ctx, catalog.byName[config.Name], config)
			if err != nil {
				return out, fmt.Errorf("verify ads config %q: %w", config.Name, err)
			}
			if !matches {
				return out, fmt.Errorf("vpn-pannel did not save the new contents of ads config %q", config.Name)
			}
		}
	}
	old := catalog.unwantedAds(want, false)
	if len(old) == 0 {
		return out, nil
	}
	final, err := v.removeLegacyAds(ctx, catalog, want, old)
	if err != nil {
		return out, err
	}
	if err := final.checkWanted(want); err != nil {
		return out, err
	}
	if remaining := final.unwantedAds(want, true); len(remaining) != 0 {
		return out, fmt.Errorf("vpn-pannel still has %d active ads configs outside the selection", len(remaining))
	}
	for _, row := range old {
		remaining := final.byID[row.ID]
		if remaining.ID == 0 || (row.Active && remaining.Ads && !remaining.Active) {
			out.Remove++
		}
	}
	return out, nil
}

func (c legacyAdsCatalog) checkWanted(want map[string]ManagedAdsConfig) error {
	for name := range want {
		row := c.byName[name]
		if row.ID == 0 || !row.Ads || !row.Active {
			return fmt.Errorf("vpn-pannel did not publish active ads config %q", name)
		}
	}
	return nil
}

func (c legacyAdsCatalog) unwantedAds(want map[string]ManagedAdsConfig, activeOnly bool) []legacyAdsRow {
	var rows []legacyAdsRow
	for _, row := range c.byID {
		if _, wanted := want[row.Name]; row.Ads && !wanted && (!activeOnly || row.Active) {
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b legacyAdsRow) int { return cmp.Compare(a.ID, b.ID) })
	return rows
}

func (v *VPNPanel) removeLegacyAds(ctx context.Context, catalog legacyAdsCatalog, want map[string]ManagedAdsConfig, old []legacyAdsRow) (legacyAdsCatalog, error) {
	// The old batch endpoint can redirect even after a failed delete. Read back
	// the actual rows before falling back to per-node deletion or deactivation.
	for batch := range slices.Chunk(old, 100) {
		form := url.Values{}
		for _, row := range batch {
			form.Add("ids", strconv.FormatUint(uint64(row.ID), 10))
		}
		if _, _, err := v.form(ctx, "/admin/v2ray/batch-delete", form); err != nil {
			return catalog, err
		}
	}
	catalog, err := v.loadLegacyAdsCatalog(ctx)
	if err != nil {
		return catalog, err
	}
	var deletedIndividually bool
	for _, row := range old {
		remaining := catalog.byID[row.ID]
		if _, wanted := want[remaining.Name]; remaining.Ads && !wanted {
			// HTTP status alone is not proof of a delete on an old panel.
			_ = v.DeleteNode(ctx, row.ID)
			deletedIndividually = true
		}
	}
	if deletedIndividually {
		catalog, err = v.loadLegacyAdsCatalog(ctx)
		if err != nil {
			return catalog, err
		}
	}
	active := catalog.unwantedAds(want, true)
	if len(active) == 0 {
		return catalog, nil
	}
	for _, row := range active {
		if err := v.SetNodeActive(ctx, row.ID, false); err != nil {
			return catalog, err
		}
	}
	return v.loadLegacyAdsCatalog(ctx)
}

func (v *VPNPanel) legacyAdminPage(ctx context.Context, path string) (*html.Node, error) {
	resp, body, err := v.do(ctx, func(token string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.BaseURL+path, nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return req, err
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vpn-pannel admin page: HTTP %d", resp.StatusCode)
	}
	return html.Parse(strings.NewReader(string(body)))
}

func (v *VPNPanel) loadLegacyAdsCatalog(ctx context.Context) (legacyAdsCatalog, error) {
	return v.loadConfigCatalog(ctx, true)
}

func (v *VPNPanel) loadConfigCatalog(ctx context.Context, uniqueNames bool) (legacyAdsCatalog, error) {
	catalog := legacyAdsCatalog{byName: map[string]legacyAdsRow{}, byID: map[uint]legacyAdsRow{}}
	for page := 1; ; page++ {
		query := url.Values{"page_size": {"200"}, "sort": {"oldest"}, "page": {strconv.Itoa(page)}}
		doc, err := v.legacyAdminPage(ctx, "/admin/v2ray?"+query.Encode())
		if err != nil {
			return catalog, err
		}
		rows, more, err := readLegacyAdsPage(doc, page)
		if err != nil {
			return catalog, err
		}
		for _, row := range rows {
			if _, exists := catalog.byID[row.ID]; exists {
				return catalog, errors.New("vpn-pannel returned the same row on multiple pages")
			}
			if _, exists := catalog.byName[row.Name]; uniqueNames && exists {
				return catalog, fmt.Errorf("vpn-pannel returned duplicate config name %q", row.Name)
			}
			catalog.byName[row.Name], catalog.byID[row.ID] = row, row
		}
		if !more {
			return catalog, nil
		}
		if len(rows) == 0 {
			return catalog, errors.New("vpn-pannel returned an empty page before the end of the list")
		}
	}
}

func readLegacyAdsPage(doc *html.Node, page int) ([]legacyAdsRow, bool, error) {
	table := legacyTag(doc, "table", func(n *html.Node) bool {
		return legacyTag(n, "th", func(th *html.Node) bool { return strings.EqualFold(legacyText(th), "ads") }) != nil
	})
	if table == nil {
		return nil, false, errors.New("vpn-pannel config list has no Ads column")
	}
	head := legacyTag(table, "thead", nil)
	body := legacyTag(table, "tbody", nil)
	if head == nil || body == nil {
		return nil, false, errors.New("vpn-pannel config list is incomplete")
	}
	headRow := legacyTag(head, "tr", nil)
	var idIndex, nameIndex, adsIndex, activeIndex, addressIndex = -1, -1, -1, -1, -1
	for i, cell := range legacyChildren(headRow, "th") {
		switch strings.ToLower(legacyText(cell)) {
		case "id":
			idIndex = i
		case "نام", "name":
			nameIndex = i
		case "ads":
			adsIndex = i
		case "آدرس", "address":
			addressIndex = i
		case "فعال", "active":
			activeIndex = i
		}
	}
	if min(idIndex, nameIndex, adsIndex, activeIndex) < 0 {
		return nil, false, errors.New("vpn-pannel config list is missing ID, name, ads or active status")
	}
	var rows []legacyAdsRow
	for _, tr := range legacyChildren(body, "tr") {
		cells := legacyChildren(tr, "td")
		checkbox := legacyTag(tr, "input", func(n *html.Node) bool { return legacyAttr(n, "name") == "ids" })
		if checkbox == nil && len(cells) <= 1 {
			continue // Empty-state row.
		}
		if len(cells) <= max(idIndex, nameIndex, adsIndex, activeIndex) {
			return nil, false, errors.New("vpn-pannel config row is incomplete")
		}
		id, err := strconv.ParseUint(legacyAttr(checkbox, "value"), 10, 64)
		if err != nil || id == 0 || legacyText(cells[idIndex]) != strconv.FormatUint(id, 10) {
			return nil, false, errors.New("vpn-pannel config row has an invalid ID")
		}
		ads, knownAds := legacyFlag(legacyText(cells[adsIndex]), true)
		active, knownActive := legacyFlag(legacyText(cells[activeIndex]), false)
		if !knownAds || !knownActive {
			return nil, false, fmt.Errorf("vpn-pannel config %d has an unrecognised ads or active value", id)
		}
		var address string
		if addressIndex >= 0 && addressIndex < len(cells) {
			address = legacyText(cells[addressIndex])
		}
		rows = append(rows, legacyAdsRow{PanelNode: PanelNode{ID: uint(id), Name: legacyText(cells[nameIndex]), Active: active}, Ads: ads, Address: address})
	}
	more := legacyTag(doc, "a", func(n *html.Node) bool {
		u, err := url.Parse(legacyAttr(n, "href"))
		if err != nil || (u.Path != "/admin/v2ray" && u.Path != "") {
			return false
		}
		next, _ := strconv.Atoi(u.Query().Get("page"))
		return next > page
	}) != nil
	return rows, more, nil
}

func legacyFlag(value string, ads bool) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "✅", "✓", "yes", "true":
		return true, true
	case "❌", "✗", "-", "—", "no", "false", "":
		return false, true
	case "ads":
		return ads, ads
	case "no ads":
		return false, ads
	case "فعال", "active", "enabled":
		return !ads, !ads
	case "غیرفعال", "inactive", "disabled":
		return false, !ads
	}
	return false, false
}

func (v *VPNPanel) legacyAdMatches(ctx context.Context, row legacyAdsRow, conf ManagedAdsConfig) (bool, error) {
	path := fmt.Sprintf("/admin/v2ray/%d/edit", row.ID)
	doc, err := v.legacyAdminPage(ctx, path)
	if err != nil {
		return false, err
	}
	form := legacyTag(doc, "form", func(n *html.Node) bool {
		return legacyAttr(n, "action") == path
	})
	field := func(name string) *html.Node {
		return legacyTag(form, "input", func(n *html.Node) bool { return legacyAttr(n, "name") == name })
	}
	if legacyAttr(field("name"), "value") != row.Name || !legacyHasAttr(field("ads"), "checked") {
		return false, errors.New("config changed in the destination during ads synchronisation")
	}
	link := legacyAttr(field("link"), "value")
	if link == "" {
		if area := legacyTag(form, "textarea", func(n *html.Node) bool { return legacyAttr(n, "name") == "link" }); area != nil {
			link = legacyText(area)
		}
	}
	country := legacyAttr(field("country"), "value")
	if country == "" {
		selectField := legacyTag(form, "select", func(n *html.Node) bool { return legacyAttr(n, "name") == "country" })
		if selected := legacyTag(selectField, "option", func(n *html.Node) bool { return legacyHasAttr(n, "selected") }); selected != nil {
			country = legacyAttr(selected, "value")
		}
	}
	return strings.TrimSpace(link) == conf.Link && strings.TrimSpace(country) == conf.Country, nil
}

func (v *VPNPanel) putLegacyAd(ctx context.Context, row legacyAdsRow, conf ManagedAdsConfig) (bool, error) {
	path := "/admin/v2ray/new"
	changed := true
	if row.ID != 0 {
		path = fmt.Sprintf("/admin/v2ray/%d/edit", row.ID)
		matches, err := v.legacyAdMatches(ctx, row, conf)
		if err != nil {
			return false, err
		}
		changed = !matches
	}
	if changed {
		if err := v.saveLegacyAd(ctx, path, conf); err != nil {
			return false, err
		}
	}
	if row.ID == 0 || row.Active {
		return changed, nil
	}
	if err := v.SetNodeActive(ctx, row.ID, true); !errors.Is(err, errNodeActivationUnavailable) {
		return changed, err
	}
	// Versions without the activation form still create new ads as active.
	// Confirm the old, inactive record is gone before reusing its name.
	if _, err := v.legacyAdMatches(ctx, row, conf); err != nil {
		return changed, err
	}
	if err := v.DeleteNode(ctx, row.ID); err != nil {
		return changed, err
	}
	catalog, err := v.loadLegacyAdsCatalog(ctx)
	if err != nil {
		return changed, err
	}
	if _, exists := catalog.byName[row.Name]; exists {
		return changed, errors.New("vpn-pannel did not remove the inactive ads config for replacement")
	}
	return true, v.saveLegacyAd(ctx, "/admin/v2ray/new", conf)
}

func (v *VPNPanel) saveLegacyAd(ctx context.Context, path string, conf ManagedAdsConfig) error {
	form := url.Values{"mode": {"link"}, "link": {conf.Link}, "country": {conf.Country}, "ads": {"on"}}
	resp, _, err := v.form(ctx, path, form)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("vpn-pannel save: HTTP %d", resp.StatusCode)
	}
	return nil
}

func legacyAdsLink(link, name string) (string, error) {
	link = strings.TrimSpace(link)
	switch {
	case strings.HasPrefix(link, "{"):
		var doc map[string]json.RawMessage
		if err := json.Unmarshal([]byte(link), &doc); err != nil {
			return "", errors.New("invalid Xray JSON")
		}
		doc["remarks"], _ = json.Marshal(name)
		if err := legacyHysteriaAddress(doc); err != nil {
			return "", err
		}
		b, err := json.Marshal(doc)
		return string(b), err
	case strings.HasPrefix(link, "vmess://"):
		raw := strings.TrimPrefix(link, "vmess://")
		var doc map[string]json.RawMessage
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			if data, err := enc.DecodeString(raw); err == nil && json.Unmarshal(data, &doc) == nil && doc != nil {
				doc["ps"], _ = json.Marshal(name)
				b, err := json.Marshal(doc)
				return "vmess://" + base64.StdEncoding.EncodeToString(b), err
			}
		}
		return "", errors.New("invalid VMess config")
	default:
		u, err := url.Parse(link)
		if err != nil || u.Hostname() == "" || (u.Scheme != "vless" && u.Scheme != "trojan") {
			return "", errors.New("unsupported ads config")
		}
		u.Fragment, u.RawFragment = name, ""
		return u.String(), nil
	}
}

// Older vpn-pannel extracts addresses from settings.servers. Xray reads the
// native address and port for Hysteria, which remain intact.
func legacyHysteriaAddress(doc map[string]json.RawMessage) error {
	var outbounds []map[string]json.RawMessage
	if err := json.Unmarshal(doc["outbounds"], &outbounds); err != nil {
		return errors.New("invalid Xray outbounds")
	}
	for _, ob := range outbounds {
		if string(ob["protocol"]) != "\"hysteria\"" {
			continue
		}
		var settings map[string]json.RawMessage
		if err := json.Unmarshal(ob["settings"], &settings); err != nil || settings == nil {
			return errors.New("invalid Hysteria outbound")
		}
		if len(settings["servers"]) == 0 && len(settings["address"]) != 0 && len(settings["port"]) != 0 {
			addr := map[string]json.RawMessage{"address": settings["address"], "port": settings["port"]}
			settings["servers"], _ = json.Marshal([]map[string]json.RawMessage{addr})
			ob["settings"], _ = json.Marshal(settings)
		}
	}
	doc["outbounds"], _ = json.Marshal(outbounds)
	return nil
}

func legacyTag(n *html.Node, tag string, match func(*html.Node) bool) *html.Node {
	if n == nil {
		return nil
	}
	if n.Type == html.ElementNode && n.Data == tag && (match == nil || match(n)) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := legacyTag(c, tag, match); found != nil {
			return found
		}
	}
	return nil
}

func legacyChildren(n *html.Node, tag string) []*html.Node {
	var out []*html.Node
	if n != nil {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && c.Data == tag {
				out = append(out, c)
			}
		}
	}
	return out
}

func legacyText(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var text strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		text.WriteString(legacyText(c))
	}
	return strings.TrimSpace(text.String())
}

func legacyAttr(n *html.Node, key string) string {
	if n != nil {
		for _, attr := range n.Attr {
			if attr.Key == key {
				return attr.Val
			}
		}
	}
	return ""
}

func legacyHasAttr(n *html.Node, key string) bool {
	if n != nil {
		for _, attr := range n.Attr {
			if attr.Key == key {
				return true
			}
		}
	}
	return false
}
