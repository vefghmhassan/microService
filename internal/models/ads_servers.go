package models

import "time"

// AdsServerPolicy is the shared selection, independent of each panel's ads mode.
type AdsServerPolicy struct {
	ID        uint   `gorm:"primaryKey" json:"-"`
	Enabled   bool   `json:"enabled"`
	ServerIDs string `gorm:"type:text" json:"-"`
	Revision  uint64 `json:"revision"`
}

// AdsDestinationSync is the last known state of the policy on a destination.
type AdsDestinationSync struct {
	DestinationID  uint       `gorm:"primaryKey;autoIncrement:false" json:"destination_id"`
	Claimed        bool       `json:"managed"`
	PolicyRevision uint64     `json:"revision"`
	PanelRevision  uint64     `json:"-"`
	PayloadHash    string     `gorm:"size:64" json:"-"`
	Configs        int        `json:"configs"`
	Removed        int        `json:"removed"`
	Error          string     `json:"error"`
	AppliedAt      *time.Time `json:"applied_at"`
}

func (d Destination) SupportsAds() bool {
	return d.Mode() == AdsOnly || d.Mode() == AdsBoth
}
