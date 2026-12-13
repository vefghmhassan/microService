package models

// LightsailIPLink records a verified Lightsail allocation or attachment. The
// instance ARN survives local server changes and identifies the AWS instance
// even if its name is reused. An account release without verified attribution
// leaves InstanceARN empty. Release intent survives worker and job restarts.
type LightsailIPLink struct {
	ARN              string   `gorm:"primaryKey"`
	InstanceARN      string   `gorm:"index;not null"`
	Name             string   `gorm:"not null"`
	Address          string   `gorm:"not null"`
	ReleaseRequested bool     `gorm:"not null;default:false"`
	OperationIDs     []string `gorm:"serializer:json;type:text"`
}
