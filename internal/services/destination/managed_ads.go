package destination

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// ErrManagedAdsUnavailable means the panel needs the existing admin routes.
var ErrManagedAdsUnavailable = errors.New("vpn-pannel does not have the managed ads API")

type ManagedAdsConfig struct {
	Key     string `json:"key"`
	Name    string `json:"name"`
	Link    string `json:"link"`
	Country string `json:"country"`
}

type ManagedAdsRequest struct {
	Enabled  bool               `json:"enabled"`
	Replace  bool               `json:"replace"`
	Revision uint64             `json:"revision"`
	Configs  []ManagedAdsConfig `json:"configs"`
}

type ManagedAdsResult struct {
	Version  int    `json:"version"`
	Enabled  bool   `json:"enabled"`
	Revision uint64 `json:"revision"`
	Configs  int    `json:"configs"`
	Remove   int    `json:"remove"`
}

func (v *VPNPanel) ManagedAdsStatus(ctx context.Context) (ManagedAdsResult, error) {
	return v.managedAds(ctx, http.MethodGet, "", nil)
}

func (v *VPNPanel) PreviewManagedAds(ctx context.Context, in ManagedAdsRequest) (ManagedAdsResult, error) {
	return v.managedAds(ctx, http.MethodPost, "/preview", &in)
}

func (v *VPNPanel) ApplyManagedAds(ctx context.Context, in ManagedAdsRequest) (ManagedAdsResult, error) {
	return v.managedAds(ctx, http.MethodPut, "", &in)
}

func (v *VPNPanel) managedAds(ctx context.Context, method, suffix string, in *ManagedAdsRequest) (ManagedAdsResult, error) {
	var out ManagedAdsResult
	payload, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	resp, body, err := v.do(ctx, func(token string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, method, v.BaseURL+"/admin/v2ray/managed-ads"+suffix, bytes.NewReader(payload))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return req, err
	})
	if err != nil {
		return out, err
	}
	if method == http.MethodGet && (resp.StatusCode == http.StatusNotFound ||
		resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented) {
		return out, ErrManagedAdsUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("vpn-pannel managed ads: HTTP %d: %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, err
	}
	if out.Version != 1 {
		return out, fmt.Errorf("vpn-pannel managed ads: unsupported API version %d", out.Version)
	}
	return out, nil
}
