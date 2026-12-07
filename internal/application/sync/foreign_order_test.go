package sync

import (
	"context"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// foreignTestOrder was paid with 100.00 CAD for one item.
type foreignTestOrder struct{ mockSimpleOrder }

func newForeignTestOrder() *foreignTestOrder {
	return &foreignTestOrder{mockSimpleOrder{
		id: "00-00000-00001", date: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC), providerName: "eBay",
		items: []providers.OrderItem{&mockOrderItem{name: "Organic Milk", quantity: 1}},
	}}
}

func (o *foreignTestOrder) ForeignTotal() string {
	if o.total != 0 {
		return ""
	}
	return "100.00 CAD"
}

func (o *foreignTestOrder) WithCharge(charge float64) providers.Order {
	converted := *o
	converted.total, converted.subtotal = charge, charge
	converted.items = []providers.OrderItem{&mockOrderItem{name: "Organic Milk", price: charge, quantity: 1}}
	return &converted
}

func TestForeignOrderLifecycle(t *testing.T) {
	const id = "00-00000-00001"
	charge := func(txID string, amount float64, change func(*monarch.Transaction)) *monarch.Transaction {
		tx := &monarch.Transaction{ID: txID, Amount: amount, PlaidName: "eBay O*" + id, Date: toMonarchDate(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC))}
		if change != nil {
			change(tx)
		}
		return tx
	}
	// The same number of US dollars on the order date must not match.
	sameNumber := charge("same-number", -100, func(tx *monarch.Transaction) {
		tx.PlaidName = "eBay O*00-00000-00002"
		tx.Date = toMonarchDate(time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC))
	})

	store := storage.NewMockRepository()
	llm := &stubLLMChat{response: `{"categorizations":[{"item_name":"Organic Milk","category_id":"groc","category_name":"Groceries","confidence":0.95}]}`}
	writes := &stubHandlerMonarch{}
	orch := newReviewTestOrchestrator(store, llm, writes, &reconciliationTestClient{detailsByID: map[string]*monarch.TransactionDetails{}})
	orch.now = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	var used map[string]bool
	order := newForeignTestOrder()
	run := func(txns ...*monarch.Transaction) (bool, *OrderReport) {
		used = map[string]bool{}
		processed, _, report, err := orch.processOrderWithReport(context.Background(), order,
			txns, used, reviewTestCatList, reviewTestMonarchCats, Options{})
		require.NoError(t, err)
		require.NotNil(t, report)
		return processed, report
	}

	for _, tt := range []struct {
		name   string
		txns   []*monarch.Transaction
		reason string
	}{
		{"no charge with the number", []*monarch.Transaction{sameNumber}, "no transaction has this foreign order's number (paid 100.00 CAD)"},
		{"several charges", []*monarch.Transaction{charge("a", -40, nil), charge("b", -32, nil)}, "several transactions have this foreign order's number (paid 100.00 CAD)"},
		{"pending", []*monarch.Transaction{charge("a", -72, func(tx *monarch.Transaction) { tx.Pending = true })}, "payment pending"},
	} {
		processed, report := run(tt.txns...)
		assert.False(t, processed, tt.name)
		assert.Contains(t, report.Reason, tt.reason, tt.name)
		entry, err := store.GetUnmatchedOrder(id)
		require.NoError(t, err)
		require.NotNil(t, entry, tt.name)
		assert.Equal(t, storage.UnmatchedStateOpen, entry.State, tt.name)
		assert.Equal(t, tt.reason, entry.Reason, tt.name)
		assert.Zero(t, entry.OrderTotal, "Canadian dollars must not be stored as US dollars")
		assert.Zero(t, entry.ExpectedAmount)
		for _, tx := range tt.txns {
			assert.Equal(t, tx != sameNumber, used[tx.ID], "%s: no other order may take a charge with this order's number", tt.name)
		}
	}

	// One cent for two items would need a split of zero.
	order.items = append(order.items, &mockOrderItem{name: "Bread", quantity: 1})
	processed, report := run(charge("cent", -0.01, nil))
	assert.False(t, processed)
	assert.Contains(t, report.Reason, "less than a cent per item (paid 100.00 CAD)")
	entry, err := store.GetUnmatchedOrder(id)
	require.NoError(t, err)
	assert.Equal(t, storage.UnmatchedStateOpen, entry.State)
	// Splitting it by hand settles the order.
	_, report = run(charge("cent", -0.01, func(tx *monarch.Transaction) { tx.HasSplits = true }))
	assert.Equal(t, "transaction already has splits", report.Reason)
	entry, err = store.GetUnmatchedOrder(id)
	require.NoError(t, err)
	assert.Equal(t, storage.UnmatchedStateResolved, entry.State)
	assert.Zero(t, llm.calls)
	order = newForeignTestOrder()

	// Posted nine days later for 72.34 US dollars.
	posted := charge("posted", -72.34, nil)
	processed, report = run(sameNumber, posted)
	assert.True(t, processed)
	assert.Equal(t, "posted", report.TransactionID)
	assert.Equal(t, 72.34, report.OrderTotal)
	record, err := store.GetRecord(id)
	require.NoError(t, err)
	assert.Equal(t, "success", record.Status)
	assert.Equal(t, 72.34, record.OrderTotal)
	require.Len(t, record.Items, 1)
	assert.Equal(t, 72.34, record.Items[0].TotalPrice)
	entry, err = store.GetUnmatchedOrder(id)
	require.NoError(t, err)
	assert.Equal(t, storage.UnmatchedStateResolved, entry.State)

	// The next sync recognizes it and reports the amount from the record.
	posted.Category = &monarch.TransactionCategory{ID: "groc", Name: "Groceries"}
	processed, report = run(sameNumber, posted)
	assert.False(t, processed)
	assert.Equal(t, OutcomeSkippedProcessed, report.Outcome)
	assert.Equal(t, 72.34, report.OrderTotal)
}
