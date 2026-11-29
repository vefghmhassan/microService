package models

import (
	"time"

	"microserver/internal/services/secret"
)

type ConnectionMonitor struct {
	ServerID    uint `gorm:"primaryKey;autoIncrement:false"`
	Enabled     bool
	RequestedAt *time.Time
}

type ConnectionCredential struct {
	ServerID uint   `gorm:"primaryKey;autoIncrement:false"`
	Port     int    `gorm:"primaryKey;autoIncrement:false"`
	Email    string `json:"-"`
}

type ConnectionRoute struct {
	ID          uint          `json:"id"`
	ServerID    uint          `gorm:"index:idx_connection_route_server,priority:1" json:"-"`
	Current     bool          `gorm:"index:idx_connection_route_server,priority:2" json:"-"`
	Epoch       string        `gorm:"size:64" json:"-"`
	Key         string        `gorm:"size:64" json:"-"`
	Version     string        `gorm:"size:64" json:"-"`
	InboundKey  string        `gorm:"size:64" json:"inbound_key"`
	Name        string        `json:"name"`
	Protocol    string        `json:"protocol"`
	Transport   string        `json:"transport"`
	Port        int           `json:"port"`
	Variant     string        `json:"variant"`
	Destination string        `json:"destination"`
	Credential  bool          `json:"credential"`
	Issue       string        `json:"issue,omitempty"`
	Config      secret.String `json:"-"`
	UpdatedAt   time.Time     `json:"-"`
}

type ConnectionSample struct {
	ServerID   uint      `gorm:"primaryKey;autoIncrement:false;index:idx_connection_sample_window,priority:1"`
	InboundKey string    `gorm:"primaryKey;size:64"`
	ASN        uint      `gorm:"primaryKey;autoIncrement:false"`
	Bucket     time.Time `gorm:"primaryKey;index:idx_connection_sample_window,priority:2;index"`
	ISP        string
	Accepted   int64
	TCPAt      *time.Time
	TCPSamples int
	RTTMs      float64
	Kbps       float64
	RetransPct float64
}

type ConnectionProbe struct {
	ID        uint       `json:"id"`
	Name      string     `json:"name"`
	ASN       uint       `json:"asn"`
	ISP       string     `json:"isp,omitempty"`
	LastSeen  *time.Time `json:"last_seen,omitempty"`
	TokenHash string     `gorm:"uniqueIndex;size:64" json:"-"`
}

type ConnectionTest struct {
	ID          uint      `gorm:"primaryKey"`
	RouteID     uint      `gorm:"index:idx_connection_test_route,priority:1"`
	ASN         uint      `gorm:"index:idx_connection_test_route,priority:2"`
	ProbeID     uint      `gorm:"index"`
	CreatedAt   time.Time `gorm:"index:idx_connection_test_route,priority:3;index"`
	ExpiresAt   time.Time
	CompletedAt *time.Time
	Outcome     string `gorm:"size:12"`
	Reason      string `gorm:"size:24"`
	LatencyMS   int64
}
