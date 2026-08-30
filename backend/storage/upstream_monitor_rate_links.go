package storage

import (
	"errors"

	"gorm.io/gorm"
)

type UpstreamMonitorRateLinks struct{ db *gorm.DB }

func NewUpstreamMonitorRateLinks(db *gorm.DB) *UpstreamMonitorRateLinks {
	return &UpstreamMonitorRateLinks{db: db}
}

func (r *UpstreamMonitorRateLinks) ListByChannels(channelIDs []uint) ([]UpstreamMonitorRateLink, error) {
	if len(channelIDs) == 0 {
		return []UpstreamMonitorRateLink{}, nil
	}
	var list []UpstreamMonitorRateLink
	if err := r.db.Where("channel_id IN ?", channelIDs).Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (r *UpstreamMonitorRateLinks) Upsert(channelID uint, monitorItemID int64, rateSnapshotID uint) (*UpstreamMonitorRateLink, error) {
	var item UpstreamMonitorRateLink
	err := r.db.Where("channel_id = ? AND monitor_item_id = ?", channelID, monitorItemID).First(&item).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		item = UpstreamMonitorRateLink{ChannelID: channelID, MonitorItemID: monitorItemID}
	}
	item.RateSnapshotID = rateSnapshotID
	if err := r.db.Save(&item).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

func (r *UpstreamMonitorRateLinks) Delete(channelID uint, monitorItemID int64) error {
	return r.db.Where("channel_id = ? AND monitor_item_id = ?", channelID, monitorItemID).
		Delete(&UpstreamMonitorRateLink{}).Error
}
