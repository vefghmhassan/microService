package destination

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"microserver/internal/services/linkgen"
)

// ConfigRecord carries the data needed to check ownership again before writing
// to an admin edit or delete form.
type ConfigRecord struct {
	PanelConfig
	Link    string
	Country string
	tags    string
}

func (v *VPNPanel) ReadConfigRecord(ctx context.Context, row PanelConfig) (ConfigRecord, error) {
	form, err := v.readAWSConfigForm(ctx, row)
	if err != nil {
		return ConfigRecord{}, err
	}
	return ConfigRecord{PanelConfig: row, Link: form.link, Country: form.values.Get("country"), tags: form.values.Get("tags")}, nil
}

func (v *VPNPanel) SaveConfigRecord(ctx context.Context, previous ConfigRecord, config ManagedAdsConfig, ads, active bool) (ConfigRecord, error) {
	if previous.ID != 0 {
		current, err := v.ReadConfigRecord(ctx, previous.PanelConfig)
		if err != nil || current != previous || current.Ads != ads {
			return ConfigRecord{}, fmt.Errorf("config %d changed before update", previous.ID)
		}
		config.Name = previous.Name
	}
	raw := config.Link
	if strings.HasPrefix(raw, "ss://") || strings.HasPrefix(raw, "hysteria2://") || strings.HasPrefix(raw, "hy2://") {
		var err error
		raw, err = linkgen.ClientJSON(raw)
		if err != nil {
			return ConfigRecord{}, err
		}
	}
	link, err := legacyAdsLink(raw, config.Name)
	if err != nil {
		return ConfigRecord{}, err
	}
	path := "/admin/v2ray/new"
	if previous.ID != 0 {
		path = fmt.Sprintf("/admin/v2ray/%d/edit", previous.ID)
	}
	country := strings.ToUpper(config.Country)
	if previous.ID == 0 || previous.Link != link || previous.Country != country {
		form := url.Values{"mode": {"link"}, "link": {link}, "country": {country}}
		if ads {
			form.Set("ads", "on")
		}
		if err := v.postAWSConfigForm(ctx, path, form); err != nil {
			return ConfigRecord{}, err
		}
	}
	rows, err := v.ListPanelConfigs(ctx)
	if err != nil {
		return ConfigRecord{}, err
	}
	for _, row := range rows {
		if row.Name != config.Name || (previous.ID != 0 && row.ID != previous.ID) || row.Ads != ads {
			continue
		}
		record, err := v.ReadConfigRecord(ctx, row)
		if err != nil {
			return ConfigRecord{}, err
		}
		if record.Link != link || record.Country != country {
			return ConfigRecord{}, fmt.Errorf("destination did not save config %d", row.ID)
		}
		if previous.tags != "" && previous.tags != record.tags {
			current, err := v.readAWSConfigForm(ctx, row)
			if err != nil {
				return ConfigRecord{}, err
			}
			current.values.Set("mode", "manual")
			current.values.Set("tags", previous.tags)
			if err := v.postAWSConfigForm(ctx, path, current.values); err != nil {
				return ConfigRecord{}, err
			}
			record, err = v.ReadConfigRecord(ctx, row)
			if err != nil || record.tags != previous.tags || record.Link != link {
				return ConfigRecord{}, fmt.Errorf("destination did not retain metadata for config %d", row.ID)
			}
		}
		if row.Active != active {
			if err := v.SetNodeActive(ctx, row.ID, active); err != nil {
				return ConfigRecord{}, err
			}
			rows, err := v.ListPanelConfigs(ctx)
			if err != nil {
				return ConfigRecord{}, err
			}
			for _, confirmed := range rows {
				if confirmed.ID == row.ID && confirmed.Ads == ads && confirmed.Active == active {
					record.Active = active
					return record, nil
				}
			}
			return ConfigRecord{}, fmt.Errorf("destination did not confirm activation of config %d", row.ID)
		}
		return record, nil
	}
	return ConfigRecord{}, errors.New("destination did not confirm the published config")
}

func (v *VPNPanel) DeleteConfigRecord(ctx context.Context, record ConfigRecord) error {
	current, err := v.ReadConfigRecord(ctx, record.PanelConfig)
	if err != nil || current != record {
		return fmt.Errorf("config %d changed before deletion", record.ID)
	}
	if err := v.DeleteNode(ctx, record.ID); err != nil {
		return err
	}
	rows, err := v.ListPanelConfigs(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.ID == record.ID {
			return fmt.Errorf("destination did not delete config %d", row.ID)
		}
	}
	return nil
}
