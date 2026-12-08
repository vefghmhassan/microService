package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"microserver/internal/models"
	"microserver/internal/services/destination"
	"microserver/internal/services/linkgen"
)

type publicationPanel interface {
	ListPanelConfigs(context.Context) ([]destination.PanelConfig, error)
	ReadConfigRecord(context.Context, destination.PanelConfig) (destination.ConfigRecord, error)
	SaveConfigRecord(context.Context, destination.ConfigRecord, destination.ManagedAdsConfig, bool, bool) (destination.ConfigRecord, error)
	DeleteConfigRecord(context.Context, destination.ConfigRecord) error
	SetNodeActive(context.Context, uint, bool) error
}

type publicationTarget struct {
	NamedDest
	panel           publicationPanel
	normal          []destination.ConfigRecord
	ads             []destination.ConfigRecord
	supportsNormal  bool
	supportsAds     bool
	otherNormal     bool
	otherAds        bool
	affectedNormal  bool
	affectedDerived bool
	affectedAds     bool
}

type publicationConnections struct {
	addresses []string
	cdn       string
	slots     map[string]bool
}

func newPublicationConnections(links, addresses []string, cdn string) publicationConnections {
	c := publicationConnections{addresses: addresses, cdn: strings.ToLower(cdn), slots: map[string]bool{}}
	for _, link := range links {
		if slot, _, err := linkgen.ConfigSlot(link, addresses...); err == nil {
			c.slots[slot] = true
		}
	}
	return c
}

func (c publicationConnections) owns(link string) bool {
	slot, _, err := linkgen.ConfigSlot(link, c.addresses...)
	if err != nil || !c.slots[slot] {
		return false
	}
	address, err := linkgen.ConfigAddress(link)
	if err != nil {
		return false
	}
	if slices.ContainsFunc(c.addresses, func(a string) bool { return normalizedAppHost(a) == normalizedAppHost(address) }) {
		return true
	}
	return c.cdn != "" && destination.ConfigUsesRouteHost(link, c.cdn)
}

// A derived config can contain dozens of servers, while the panel's Address
// column only reports the first outbound.
func (c publicationConnections) derivedMembers(link string) (own, other bool) {
	var doc struct {
		Outbounds []json.RawMessage `json:"outbounds"`
	}
	if err := json.Unmarshal([]byte(link), &doc); err != nil {
		return c.owns(link), false
	}
	for _, outbound := range doc.Outbounds {
		single := `{"outbounds":[` + string(outbound) + `]}`
		if _, _, err := linkgen.ConfigSlot(single); err != nil {
			continue
		}
		if c.owns(single) {
			own = true
		} else {
			other = true
		}
	}
	return own, other
}

func (o *Orchestrator) planServerPublication(ctx context.Context, s *models.Server, links, addresses []string) ([]publicationTarget, error) {
	connections := newPublicationConnections(links, addresses, s.CDNHostname)
	if len(connections.slots) == 0 {
		return nil, errors.New("مالکیت کانفیگ‌های فعلی سرور قابل تشخیص نیست")
	}
	var out []publicationTarget
	for _, d := range o.Dests() {
		target, err := o.scanPublicationTarget(ctx, d, s, connections)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", d.Name, err)
		}
		out = append(out, target)
	}
	return out, nil
}

func (o *Orchestrator) scanPublicationTarget(ctx context.Context, d NamedDest, s *models.Server, c publicationConnections) (publicationTarget, error) {
	t := publicationTarget{NamedDest: d, supportsAds: slices.Contains(d.Ads, true), supportsNormal: len(d.Ads) == 0 || slices.Contains(d.Ads, false)}
	var ok bool
	t.panel, ok = d.Destination.(publicationPanel)
	if !ok {
		return t, errors.New("پنل مقصد بررسی بر اساس شناسه را پشتیبانی نمی‌کند")
	}
	tracked := map[uint]string{}
	for _, model := range []any{&models.NodeUpload{}, &models.SmartUpload{}} {
		var rows []struct {
			PanelNodeID uint
			Name        string
		}
		if err := o.DB.Model(model).Where("destination_id = ?", d.ID).Select("panel_node_id, name").Find(&rows).Error; err != nil {
			return t, err
		}
		for _, row := range rows {
			if row.PanelNodeID != 0 {
				tracked[row.PanelNodeID] = row.Name
			}
		}
	}
	managed, err := o.managedAdsDestinations()
	if err != nil {
		return t, err
	}
	known, err := adsOnlyRecords(s)
	if err != nil {
		return t, err
	}
	rows, err := t.panel.ListPanelConfigs(ctx)
	if err != nil {
		return t, err
	}
	for _, row := range rows {
		derived := tracked[row.ID] != "" && tracked[row.ID] == row.Name
		addr := normalizedAppHost(row.Address)
		ours := slices.ContainsFunc(c.addresses, func(a string) bool { return normalizedAppHost(a) == addr })
		identified := strings.HasPrefix(row.Name, publicationPrefix(s.ID, row.Ads))
		if !derived && !ours && !identified && known[d.ID][row.ID] == "" && c.cdn == "" {
			t.noteOther(row)
			continue
		}
		record, err := t.panel.ReadConfigRecord(ctx, row)
		if err != nil {
			return t, err
		}
		own, other := c.derivedMembers(record.Link)
		if derived || (row.Ads && managed[d.ID] && other) {
			if row.Active && own {
				if row.Ads {
					t.affectedAds = true
				} else {
					t.affectedNormal, t.affectedDerived = true, true
				}
			}
			if !own || other {
				t.noteOther(row)
			}
			continue
		}
		ownedBefore := known[d.ID][row.ID] == publicationRecordHash(record)
		if !ownedBefore && own && ((ours && o.addressInUse(row.Address, s.ID)) || (c.cdn != "" && o.addressInUse(s.CDNHostname, s.ID) && destination.ConfigUsesRouteHost(record.Link, c.cdn))) {
			return t, fmt.Errorf("مالکیت کانفیگ #%d روی آدرس مشترک تأیید نشد", row.ID)
		}
		if !ownedBefore && (!c.owns(record.Link) || other) {
			switch {
			case identified || own:
				return t, fmt.Errorf("مالکیت کانفیگ #%d مبهم است", row.ID)
			case ours && !o.addressInUse(row.Address, s.ID):
				return t, fmt.Errorf("مالکیت کانفیگ #%d روی آدرس سرور تأیید نشد", row.ID)
			default:
				t.noteOther(row)
			}
			continue
		}
		if row.Ads {
			t.ads = append(t.ads, record)
			t.affectedAds = t.affectedAds || row.Active
		} else {
			t.normal = append(t.normal, record)
			t.affectedNormal = t.affectedNormal || row.Active
		}
	}
	return t, nil
}

func (t *publicationTarget) noteOther(row destination.PanelConfig) {
	if row.Active && row.Ads {
		t.otherAds = true
	}
	if row.Active && !row.Ads {
		t.otherNormal = true
	}
}

func publicationPrefix(id uint, ads bool) string {
	if ads {
		return fmt.Sprintf("ms-%d-ads-", id)
	}
	return fmt.Sprintf("ms-%d-normal-", id)
}

func (o *Orchestrator) publishDirectRecords(ctx context.Context, t publicationTarget, s *models.Server, links, addresses []string, ads, active bool) error {
	old := t.normal
	if ads {
		old = t.ads
	}
	bySlot := map[string][]destination.ConfigRecord{}
	for _, row := range old {
		if slot, _, err := linkgen.ConfigSlot(row.Link, addresses...); err == nil {
			bySlot[slot] = append(bySlot[slot], row)
		}
	}
	seen := map[string]bool{}
	for _, link := range links {
		slot, _, err := linkgen.ConfigSlot(link, addresses...)
		if err != nil {
			return err
		}
		if seen[slot] {
			return errors.New("کانفیگ‌های سرور شناسهٔ اتصال یکسان دارند")
		}
		seen[slot] = true
		rows := bySlot[slot]
		if len(rows) == 0 {
			rows = []destination.ConfigRecord{{}}
		}
		for _, row := range rows {
			cfg := destination.ManagedAdsConfig{Name: publicationPrefix(s.ID, ads) + slot[:16], Link: link, Country: s.Country}
			if row.ID == 0 && !active {
				continue
			}
			saved, err := t.panel.SaveConfigRecord(ctx, row, cfg, ads, active)
			if err != nil {
				return err
			}
			if err := o.rememberPublicationRecord(s, t.ID, saved); err != nil {
				return err
			}
		}
	}
	return nil
}

func adsOnlyRecords(s *models.Server) (map[uint]map[uint]string, error) {
	out := map[uint]map[uint]string{}
	if s.AdsOnlyRecords != "" {
		if err := json.Unmarshal([]byte(s.AdsOnlyRecords), &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func publicationRecordHash(row destination.ConfigRecord) string {
	return hashOf(row.Name, row.Address, row.Link, fmt.Sprint(row.Ads))
}

func (o *Orchestrator) rememberPublicationRecord(s *models.Server, destID uint, row destination.ConfigRecord) error {
	known, err := adsOnlyRecords(s)
	if err != nil {
		return err
	}
	if known[destID] == nil {
		known[destID] = map[uint]string{}
	}
	digest := publicationRecordHash(row)
	if known[destID][row.ID] == digest {
		return nil
	}
	known[destID][row.ID] = digest
	data, err := json.Marshal(known)
	if err != nil {
		return err
	}
	s.AdsOnlyRecords = string(data)
	return o.DB.Model(s).UpdateColumn("ads_only_records", s.AdsOnlyRecords).Error
}

// readDerivedPublication verifies the tracked ID and mode before a targeted
// reconciliation uses a Smart or Balancer row.
func readDerivedPublication(ctx context.Context, d NamedDest, row *models.SmartUpload, ads bool) (publicationPanel, []destination.PanelConfig, destination.ConfigRecord, error) {
	panel, ok := d.Destination.(publicationPanel)
	if !ok {
		return nil, nil, destination.ConfigRecord{}, errors.New("پنل مقصد بررسی بر اساس شناسه را پشتیبانی نمی‌کند")
	}
	rows, err := panel.ListPanelConfigs(ctx)
	if err != nil {
		return nil, nil, destination.ConfigRecord{}, err
	}
	for _, cfg := range rows {
		if row.PanelNodeID != 0 && cfg.ID == row.PanelNodeID {
			if cfg.Name != row.Name || cfg.Ads != ads {
				return nil, nil, destination.ConfigRecord{}, fmt.Errorf("هویت کانفیگ تجمیعی #%d تغییر کرده است", cfg.ID)
			}
			record, err := panel.ReadConfigRecord(ctx, cfg)
			return panel, rows, record, err
		}
	}
	return panel, rows, destination.ConfigRecord{}, nil
}

func (o *Orchestrator) pushDerivedPublication(ctx context.Context, w smartWant, row *models.SmartUpload) (bool, error) {
	panel, rows, current, err := readDerivedPublication(ctx, w.dest, row, w.key.Ads)
	if err != nil {
		return false, err
	}
	if w.off != "" {
		if err := removeDerivedPublication(ctx, panel, rows, current); err != nil {
			return false, err
		}
		row.Name, row.PanelNodeID, row.Active = w.name, 0, false
		return current.ID != 0, nil
	}
	if current.ID != 0 && current.Name != w.name {
		return false, fmt.Errorf("نام کانفیگ تجمیعی #%d در این عملیات تغییر کرده است", current.ID)
	}
	cfg := destination.ManagedAdsConfig{Name: w.name, Link: w.json, Country: w.country}
	if current.ID == 0 {
		for _, other := range rows {
			if other.Name == w.name {
				actual, err := panel.ReadConfigRecord(ctx, other)
				if err != nil {
					return false, err
				}
				if actual.Ads != w.key.Ads || actual.Link != cfg.Link {
					return false, fmt.Errorf("کانفیگ تجمیعی %q با رکورد دیگری هم‌نام است", w.name)
				}
				current = actual
				break
			}
		}
	}
	next, err := panel.SaveConfigRecord(ctx, current, cfg, w.key.Ads, true)
	if err != nil {
		return false, err
	}
	row.Name, row.PanelNodeID, row.Active = w.name, next.ID, true
	row.Hash, row.Outbounds = hashOf(w.json, w.country, fmt.Sprint(w.key.Ads)), w.outbounds
	if next != current {
		row.PushedAt = timeNow()
	}
	return next != current, nil
}

func removeDerivedPublication(ctx context.Context, panel publicationPanel, rows []destination.PanelConfig, record destination.ConfigRecord) error {
	if record.ID == 0 {
		return nil
	}
	if record.Active && !slices.ContainsFunc(rows, func(row destination.PanelConfig) bool {
		return row.ID != record.ID && row.Active && row.Ads == record.Ads
	}) {
		return errors.New("حذف آخرین کانفیگ فعال این دسته ممکن نیست")
	}
	return panel.DeleteConfigRecord(ctx, record)
}

func normalizedAppHost(host string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]."))
}
