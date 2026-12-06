package destination

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/html"
	"microserver/internal/services/linkgen"
)

type AWSConfig struct {
	Key  string
	Name string
	Link string
}

type AWSConfigsRequest struct {
	Preview      bool
	Create       bool
	RequireMatch bool
	// An optional mode can be absent, but existing rows must still match.
	AllowMissingMode bool
	Ads              bool
	Country          string
	CurrentAddress   string
	PreviousAddress  string
	Configs          []AWSConfig
	ExpectedIDs      map[string]uint
}

type awsConfigForm struct {
	values url.Values
	link   string
}

func (v *VPNPanel) readAWSConfigForm(ctx context.Context, row legacyAdsRow) (awsConfigForm, error) {
	path := fmt.Sprintf("/admin/v2ray/%d/edit", row.ID)
	doc, err := v.legacyAdminPage(ctx, path)
	if err != nil {
		return awsConfigForm{}, err
	}
	form := legacyTag(doc, "form", func(n *html.Node) bool { return legacyAttr(n, "action") == path })
	if form == nil {
		return awsConfigForm{}, errors.New("vpn-pannel config edit form is missing")
	}
	field := func(tag, name string) *html.Node {
		return legacyTag(form, tag, func(n *html.Node) bool { return legacyAttr(n, "name") == name })
	}
	values := url.Values{}
	for _, key := range []string{"name", "address", "port", "tags", "country", "protocol"} {
		value := legacyAttr(field("input", key), "value")
		if selectNode := field("select", key); selectNode != nil {
			option := legacyTag(selectNode, "option", func(n *html.Node) bool { return legacyHasAttr(n, "selected") })
			if option == nil {
				option = legacyTag(selectNode, "option", nil)
			}
			if legacyHasAttr(option, "value") {
				value = legacyAttr(option, "value")
			} else if option != nil {
				value = legacyText(option)
			}
		}
		values.Set(key, value)
	}
	ads := legacyHasAttr(field("input", "ads"), "checked")
	if values.Get("name") != row.Name || ads != row.Ads || (row.Address != "" && row.Address != values.Get("address")) {
		return awsConfigForm{}, fmt.Errorf("destination config %d changed during preflight", row.ID)
	}
	if ads {
		values.Set("ads", "on")
	}
	link := legacyAttr(field("input", "link"), "value")
	if area := field("textarea", "link"); area != nil {
		link = legacyText(area)
	}
	return awsConfigForm{values, strings.TrimSpace(link)}, nil
}

type awsConfigEdit struct {
	config AWSConfig
	row    legacyAdsRow
	form   awsConfigForm
	link   string
}

type awsConfigCandidate struct {
	row  legacyAdsRow
	form awsConfigForm
}

// ApplyAWSConfigs uses the existing list and edit pages. Preview and apply both
// resolve an exact connection to existing row IDs. A retry finds the same
// records even if an earlier edit already changed their labels.
func (v *VPNPanel) ApplyAWSConfigs(ctx context.Context, in AWSConfigsRequest) (map[string]uint, error) {
	catalog, err := v.loadLegacyAdsCatalog(ctx)
	if err != nil {
		return nil, err
	}
	edits, err := v.planAWSConfigEdits(ctx, catalog, in)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]uint, len(edits))
	for _, edit := range edits {
		ids[edit.config.Key] = edit.row.ID
	}
	if in.Preview || len(edits) == 0 {
		return ids, nil
	}
	if in.ExpectedIDs != nil && !maps.Equal(in.ExpectedIDs, ids) {
		return nil, errors.New("published AWS configs changed after preview")
	}
	for _, edit := range edits {
		if err := v.saveAWSConfigEdit(ctx, edit, in); err != nil {
			return nil, fmt.Errorf("%q: %w", edit.config.Name, err)
		}
	}
	return v.verifyAWSConfigEdits(ctx, edits, in.Ads)
}

func (v *VPNPanel) planAWSConfigEdits(ctx context.Context, catalog legacyAdsCatalog, in AWSConfigsRequest) ([]awsConfigEdit, error) {
	addresses, keys, names := map[string]bool{}, map[string]bool{}, map[string]bool{}
	configAddresses, signatures, owners := map[string]string{}, map[string]string{}, map[string]string{}
	if in.PreviousAddress != "" {
		addresses[in.PreviousAddress] = true
	}
	for _, config := range in.Configs {
		name := strings.ToLower(config.Name)
		if config.Key == "" || name == "" || keys[config.Key] || names[name] {
			return nil, errors.New("invalid or duplicate AWS config name/key")
		}
		address, err := linkgen.ConfigAddress(config.Link)
		if err != nil || address == "" {
			return nil, errors.New("invalid AWS config connection data")
		}
		signature, err := awsConnectionSignature(config.Link, in)
		if err != nil {
			return nil, fmt.Errorf("%q: invalid AWS config connection data", config.Name)
		}
		if other := owners[signature]; other != "" {
			return nil, fmt.Errorf("کانفیگ‌های فعلی %q و %q اتصال یکسان دارند؛ مشخص نیست کدام نام باید به رکورد مقصد داده شود", other, config.Name)
		}
		configAddresses[config.Key], signatures[config.Key], owners[signature] = address, signature, config.Name
		keys[config.Key], names[name], addresses[address] = true, true, true
	}
	connections := map[string][]awsConfigCandidate{}
	holders := map[string][]uint{}
	report := awsConfigMatchReport{}
	for _, row := range catalog.byID {
		name := strings.ToLower(row.Name)
		holders[name] = append(holders[name], row.ID)
		if row.Address != "" && !addresses[row.Address] {
			continue
		}
		if row.Ads != in.Ads {
			if addresses[row.Address] {
				report.reject(row.ID, "نوع انتشار متفاوت است")
				report.wrongMode++
			}
			continue
		}
		form, err := v.readAWSConfigForm(ctx, row)
		if err != nil {
			return nil, err
		}
		if !addresses[form.values.Get("address")] {
			continue
		}
		report.sameMode++
		if form.link == "" {
			report.reject(row.ID, "لینک ذخیره‌شده خالی است")
			continue
		}
		signature, err := awsConnectionSignature(form.link, in)
		if err != nil {
			report.reject(row.ID, "فرمت لینک قابل مقایسه نیست")
			continue // An unrelated protocol on the same address may have no comparable link.
		}
		report.comparable = append(report.comparable, awsComparableRow{row.ID, form.link})
		connections[signature] = append(connections[signature], awsConfigCandidate{row, form})
	}
	var edits []awsConfigEdit
	for _, config := range in.Configs {
		matches := connections[signatures[config.Key]]
		if len(matches) == 0 && !in.Create {
			continue
		}
		planned, err := awsConfigEditsForMatches(in.Create, config, configAddresses[config.Key], matches, holders, names)
		if err != nil {
			return nil, err
		}
		edits = append(edits, planned...)
	}
	if in.RequireMatch && len(edits) == 0 && !(in.AllowMissingMode && report.sameMode == 0) {
		return nil, report.noMatch(len(catalog.byID), addresses, in)
	}
	return edits, nil
}

func awsConfigEditsForMatches(create bool, config AWSConfig, address string, matches []awsConfigCandidate, holders map[string][]uint, names map[string]bool) ([]awsConfigEdit, error) {
	if len(matches) == 0 {
		matches = []awsConfigCandidate{{}}
	} else {
		priority := func(candidate awsConfigCandidate) int {
			switch {
			case strings.EqualFold(candidate.row.Name, config.Name):
				return 0
			case candidate.form.values.Get("address") == address && candidate.row.Active:
				return 1
			case candidate.form.values.Get("address") == address:
				return 2
			default:
				return 3
			}
		}
		slices.SortFunc(matches, func(a, b awsConfigCandidate) int {
			return cmp.Or(cmp.Compare(priority(a), priority(b)), cmp.Compare(a.row.ID, b.row.ID))
		})
	}
	var edits []awsConfigEdit
	for i, candidate := range matches {
		edit := awsConfigEdit{config: config, row: candidate.row, form: candidate.form, link: config.Link}
		if i != 0 {
			// Distinguish retained copies by destination ID. The suffix stays
			// stable when rows are reordered, activated, or removed.
			suffix := fmt.Sprintf("-%d", candidate.row.ID)
			base := []rune(config.Name)
			edit.config.Name = string(base[:min(len(base), 100-len(suffix))]) + suffix
			edit.config.Key = fmt.Sprintf("%s/duplicate/%d", config.Key, candidate.row.ID)
			alias := strings.ToLower(edit.config.Name)
			if names[alias] {
				return nil, fmt.Errorf("config name %q is already requested", edit.config.Name)
			}
			names[alias] = true
		}
		if candidate.row.ID != 0 && (!create || i != 0) {
			edit.link = candidate.form.link
		}
		for _, holder := range holders[strings.ToLower(edit.config.Name)] {
			if holder != edit.row.ID {
				return nil, fmt.Errorf("config name %q is already in use (رکورد #%d)", edit.config.Name, holder)
			}
		}
		link, err := legacyAdsLink(edit.link, edit.config.Name)
		if err != nil {
			return nil, fmt.Errorf("%q: cannot set AWS config label", edit.config.Name)
		}
		edit.link = link
		edits = append(edits, edit)
	}
	return edits, nil
}

func (v *VPNPanel) saveAWSConfigEdit(ctx context.Context, edit awsConfigEdit, in AWSConfigsRequest) error {
	if edit.row.ID == 0 {
		form := url.Values{"mode": {"link"}, "link": {edit.link}, "country": {strings.ToUpper(in.Country)}}
		if in.Ads {
			form.Set("ads", "on")
		}
		return v.postAWSConfigForm(ctx, "/admin/v2ray/new", form)
	}
	if edit.row.Name == edit.config.Name && edit.form.link == edit.link {
		return nil
	}
	path := fmt.Sprintf("/admin/v2ray/%d/edit", edit.row.ID)
	current, err := v.readAWSConfigForm(ctx, edit.row)
	if err != nil || current.link != edit.form.link || current.values.Encode() != edit.form.values.Encode() {
		return fmt.Errorf("destination config %d changed before edit", edit.row.ID)
	}
	form := url.Values{"mode": {"link"}, "link": {edit.link}, "country": {current.values.Get("country")}}
	if in.Ads {
		form.Set("ads", "on")
	}
	if err := v.postAWSConfigForm(ctx, path, form); err != nil {
		return err
	}
	if current.values.Get("tags") != "" {
		// The link tab replaces tags from the parsed link. The manual tab can
		// restore the saved tags without touching the newly labelled raw link.
		updated := edit.row
		updated.Name, updated.Address = edit.config.Name, ""
		metadata, err := v.readAWSConfigForm(ctx, updated)
		if err != nil {
			return fmt.Errorf("restoring destination tags: %w", err)
		}
		metadata.values.Set("mode", "manual")
		metadata.values.Set("tags", current.values.Get("tags"))
		if err := v.postAWSConfigForm(ctx, path, metadata.values); err != nil {
			return fmt.Errorf("restoring destination tags: %w", err)
		}
	}
	return nil
}

func (v *VPNPanel) postAWSConfigForm(ctx context.Context, path string, form url.Values) error {
	resp, _, err := v.form(ctx, path, form)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		return nil
	}
	return fmt.Errorf("vpn-pannel config save: HTTP %d", resp.StatusCode)
}

func (v *VPNPanel) verifyAWSConfigEdits(ctx context.Context, edits []awsConfigEdit, ads bool) (map[string]uint, error) {
	catalog, err := v.loadLegacyAdsCatalog(ctx)
	if err != nil {
		return nil, err
	}
	confirmed := make(map[string]uint, len(edits))
	for _, edit := range edits {
		row := catalog.byName[edit.config.Name]
		if row.ID == 0 || row.Ads != ads || (edit.row.ID != 0 && (row.ID != edit.row.ID || row.Active != edit.row.Active)) {
			return nil, fmt.Errorf("destination did not confirm the record for %q", edit.config.Name)
		}
		readback, err := v.readAWSConfigForm(ctx, row)
		if err != nil {
			return nil, err
		}
		if readback.link != edit.link || (edit.row.ID != 0 && (readback.values.Get("tags") != edit.form.values.Get("tags") || readback.values.Get("country") != edit.form.values.Get("country"))) {
			return nil, fmt.Errorf("destination did not confirm the link or metadata for %q", edit.config.Name)
		}
		confirmed[edit.config.Key] = row.ID
	}
	return confirmed, nil
}

// A legacy record can still point at an earlier address of this server. Ignore
// the dial address only for that explicit current/previous pair, and keep all
// transport, credential and routing fields in the comparison.
func awsConnectionSignature(raw string, in AWSConfigsRequest) (string, error) {
	link, err := legacyAdsLink(raw, "aws-config")
	if err != nil {
		return "", err
	}
	address, err := linkgen.ConfigAddress(link)
	if err != nil {
		return "", err
	}
	normalize := in.PreviousAddress != "" && in.CurrentAddress != "" && in.CurrentAddress != in.PreviousAddress &&
		(address == in.CurrentAddress || address == in.PreviousAddress)
	switch {
	case strings.HasPrefix(link, "{"):
		var config map[string]any
		decoder := json.NewDecoder(strings.NewReader(link))
		decoder.UseNumber()
		if err := decoder.Decode(&config); err != nil {
			return "", err
		}
		if normalize {
			normalizeAWSJSONAddress(config, address)
		}
		encoded, err := json.Marshal(config)
		return string(encoded), err
	case strings.HasPrefix(link, "vmess://"):
		if !normalize {
			return link, nil
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(link, "vmess://"))
		if err != nil {
			return "", err
		}
		var config map[string]json.RawMessage
		if err := json.Unmarshal(raw, &config); err != nil {
			return "", err
		}
		config["add"] = json.RawMessage(`"aws-server.invalid"`)
		encoded, err := json.Marshal(config)
		return "vmess://" + base64.StdEncoding.EncodeToString(encoded), err
	default:
		uri, err := url.Parse(link)
		if err != nil {
			return "", err
		}
		if normalize {
			uri.Host = net.JoinHostPort("aws-server.invalid", uri.Port())
		}
		uri.RawQuery = uri.Query().Encode()
		return uri.String(), nil
	}
}

func normalizeAWSJSONAddress(config map[string]any, address string) {
	outbounds, _ := config["outbounds"].([]any)
	for _, value := range outbounds {
		outbound, _ := value.(map[string]any)
		settings, _ := outbound["settings"].(map[string]any)
		if settings["address"] == address {
			settings["address"] = "aws-server.invalid"
		}
		for _, key := range []string{"servers", "vnext"} {
			peers, _ := settings[key].([]any)
			for _, value := range peers {
				peer, _ := value.(map[string]any)
				if peer["address"] == address {
					peer["address"] = "aws-server.invalid"
				}
			}
		}
	}
}
