package storage

import (
	"time"

	"gorm.io/gorm"
)

// Finance persists the manually confirmed cash ledger.
type Finance struct{ db *gorm.DB }

func NewFinance(db *gorm.DB) *Finance { return &Finance{db: db} }

func (r *Finance) Create(entry *FinanceEntry) error { return r.db.Create(entry).Error }
func (r *Finance) Update(entry *FinanceEntry) error { return r.db.Save(entry).Error }
func (r *Finance) Delete(id uint) error             { return r.db.Delete(&FinanceEntry{}, id).Error }

func (r *Finance) Find(id uint) (*FinanceEntry, error) {
	var entry FinanceEntry
	if err := r.db.First(&entry, id).Error; err != nil {
		return nil, err
	}
	return &entry, nil
}

func (r *Finance) List(channelID *uint, from, to *time.Time) ([]FinanceEntry, error) {
	q := r.db.Model(&FinanceEntry{})
	if channelID != nil {
		q = q.Where("channel_id = ?", *channelID)
	}
	if from != nil {
		q = q.Where("occurred_at >= ?", *from)
	}
	if to != nil {
		q = q.Where("occurred_at <= ?", *to)
	}
	var entries []FinanceEntry
	if err := q.Order("occurred_at DESC").Order("id DESC").Find(&entries).Error; err != nil {
		return nil, err
	}
	return entries, nil
}
