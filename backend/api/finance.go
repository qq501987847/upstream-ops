package api

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

func registerFinance(g *gin.RouterGroup, d *Deps) {
	g.GET("/finance", func(c *gin.Context) { listFinance(c, d) })
	g.POST("/finance", func(c *gin.Context) { createFinance(c, d) })
	g.PUT("/finance/:id", func(c *gin.Context) { updateFinance(c, d) })
	g.DELETE("/finance/:id", func(c *gin.Context) { deleteFinance(c, d) })
}

type financeEntryInput struct {
	ChannelID     *uint                        `json:"channel_id"`
	Kind          storage.FinanceEntryKind     `json:"kind"`
	Amount        float64                      `json:"amount"`
	Currency      string                       `json:"currency"`
	PaymentMethod storage.FinancePaymentMethod `json:"payment_method"`
	Note          string                       `json:"note"`
	OccurredAt    time.Time                    `json:"occurred_at"`
}

type financeSummary struct {
	Recharge    float64 `json:"recharge"`
	Income      float64 `json:"income"`
	Expense     float64 `json:"expense"`
	Refund      float64 `json:"refund"`
	NetCashFlow float64 `json:"net_cash_flow"`
	TotalCost   float64 `json:"total_cost"`
}

type financeChannelSummary struct {
	ChannelID   *uint   `json:"channel_id,omitempty"`
	ChannelName string  `json:"channel_name"`
	Recharge    float64 `json:"recharge"`
	Income      float64 `json:"income"`
	Expense     float64 `json:"expense"`
	Refund      float64 `json:"refund"`
	NetCashFlow float64 `json:"net_cash_flow"`
	TotalCost   float64 `json:"total_cost"`
}

func listFinance(c *gin.Context, d *Deps) {
	if d.Finance == nil || d.Channels == nil {
		fail(c, http.StatusServiceUnavailable, errors.New("finance storage unavailable"))
		return
	}
	channelID, err := optionalUintQuery(c, "channel_id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	from, err := optionalFinanceTime(c.Query("from"), false)
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	to, err := optionalFinanceTime(c.Query("to"), true)
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	entries, err := d.Finance.List(channelID, from, to)
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	channels, err := d.Channels.List()
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	names := make(map[uint]string, len(channels))
	summaries := make(map[uint]*financeChannelSummary, len(channels))
	for _, channel := range channels {
		names[channel.ID] = channel.Name
		if channelID != nil && channel.ID != *channelID {
			continue
		}
		cost := 0.0
		if channel.TotalCost != nil {
			cost = *channel.TotalCost
		}
		summaries[channel.ID] = &financeChannelSummary{ChannelID: ptrUint(channel.ID), ChannelName: channel.Name, TotalCost: cost}
	}
	all := financeSummary{}
	unassigned := &financeChannelSummary{ChannelName: "未归属平台"}
	for _, entry := range entries {
		addFinanceEntry(&all, entry)
		if entry.ChannelID == nil {
			addFinanceChannelEntry(unassigned, entry)
			continue
		}
		summary, ok := summaries[*entry.ChannelID]
		if !ok {
			summary = &financeChannelSummary{ChannelID: ptrUint(*entry.ChannelID), ChannelName: "已删除平台"}
			summaries[*entry.ChannelID] = summary
		}
		addFinanceChannelEntry(summary, entry)
	}
	for _, channel := range channels {
		if (channelID == nil || channel.ID == *channelID) && channel.TotalCost != nil {
			all.TotalCost += *channel.TotalCost
		}
	}
	channelSummaries := make([]financeChannelSummary, 0, len(summaries)+1)
	for _, channel := range channels {
		if channelID != nil && channel.ID != *channelID {
			continue
		}
		summary := summaries[channel.ID]
		if summary.Recharge != 0 || summary.Income != 0 || summary.Expense != 0 || summary.Refund != 0 || summary.TotalCost != 0 {
			channelSummaries = append(channelSummaries, *summary)
		}
	}
	if unassigned.Recharge != 0 || unassigned.Income != 0 || unassigned.Expense != 0 || unassigned.Refund != 0 {
		channelSummaries = append(channelSummaries, *unassigned)
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"entries": entries, "summary": all, "channels": channelSummaries, "channel_names": names,
	}})
}

func createFinance(c *gin.Context, d *Deps) {
	var in financeEntryInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	entry, err := buildFinanceEntry(in, d)
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if err := d.Finance.Create(entry); err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": entry})
}

func updateFinance(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	entry, err := d.Finance.Find(id)
	if err != nil {
		fail(c, http.StatusNotFound, err)
		return
	}
	var in financeEntryInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	next, err := buildFinanceEntry(in, d)
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	next.ID, next.CreatedAt = entry.ID, entry.CreatedAt
	if err := d.Finance.Update(next); err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": next})
}

func deleteFinance(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if err := d.Finance.Delete(id); err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func buildFinanceEntry(in financeEntryInput, d *Deps) (*storage.FinanceEntry, error) {
	if !validFinanceKind(in.Kind) {
		return nil, errors.New("invalid finance entry kind")
	}
	if !isFinitePositive(in.Amount) {
		return nil, errors.New("amount must be greater than zero")
	}
	paymentMethod := in.PaymentMethod
	if paymentMethod == "" {
		paymentMethod = storage.FinancePaymentOther
	}
	if !validFinancePaymentMethod(paymentMethod) {
		return nil, errors.New("invalid finance payment method")
	}
	if in.ChannelID != nil {
		if _, err := d.Channels.FindByID(*in.ChannelID); err != nil {
			return nil, errors.New("channel not found")
		}
	}
	occurredAt := in.OccurredAt
	if occurredAt.IsZero() {
		occurredAt = time.Now()
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}
	if len(currency) > 12 {
		return nil, errors.New("currency is too long")
	}
	return &storage.FinanceEntry{ChannelID: in.ChannelID, Kind: in.Kind, Amount: in.Amount, Currency: currency, PaymentMethod: paymentMethod, Note: strings.TrimSpace(in.Note), OccurredAt: occurredAt}, nil
}

func optionalUintQuery(c *gin.Context, key string) (*uint, error) {
	if strings.TrimSpace(c.Query(key)) == "" {
		return nil, nil
	}
	id, err := uintParamFromString(c.Query(key))
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func uintParamFromString(value string) (uint, error) {
	id, err := strconv.ParseUint(value, 10, 64)
	if err != nil || id == 0 {
		return 0, errors.New("invalid id")
	}
	return uint(id), nil
}

func optionalFinanceTime(value string, endOfDay bool) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		parsed, err = time.Parse("2006-01-02", value)
		if err != nil {
			return nil, errors.New("time must be RFC3339 or YYYY-MM-DD")
		}
		if endOfDay {
			parsed = parsed.Add(24*time.Hour - time.Nanosecond)
		}
	}
	return &parsed, nil
}

func validFinanceKind(kind storage.FinanceEntryKind) bool {
	return kind == storage.FinanceEntryRecharge || kind == storage.FinanceEntryIncome || kind == storage.FinanceEntryExpense || kind == storage.FinanceEntryRefund
}

func validFinancePaymentMethod(method storage.FinancePaymentMethod) bool {
	return method == storage.FinancePaymentWeChat || method == storage.FinancePaymentAlipay || method == storage.FinancePaymentBank || method == storage.FinancePaymentCash || method == storage.FinancePaymentOther
}

func isFinitePositive(amount float64) bool {
	return amount > 0 && !math.IsNaN(amount) && !math.IsInf(amount, 0)
}
func ptrUint(value uint) *uint { return &value }

func addFinanceEntry(summary *financeSummary, entry storage.FinanceEntry) {
	switch entry.Kind {
	case storage.FinanceEntryRecharge:
		summary.Recharge += entry.Amount
	case storage.FinanceEntryIncome:
		summary.Income += entry.Amount
	case storage.FinanceEntryExpense:
		summary.Expense += entry.Amount
	case storage.FinanceEntryRefund:
		summary.Refund += entry.Amount
	}
	summary.NetCashFlow = summary.Income + summary.Refund - summary.Recharge - summary.Expense
}

func addFinanceChannelEntry(summary *financeChannelSummary, entry storage.FinanceEntry) {
	switch entry.Kind {
	case storage.FinanceEntryRecharge:
		summary.Recharge += entry.Amount
	case storage.FinanceEntryIncome:
		summary.Income += entry.Amount
	case storage.FinanceEntryExpense:
		summary.Expense += entry.Amount
	case storage.FinanceEntryRefund:
		summary.Refund += entry.Amount
	}
	summary.NetCashFlow = summary.Income + summary.Refund - summary.Recharge - summary.Expense
}
