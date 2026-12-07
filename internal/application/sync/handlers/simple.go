package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// SimpleHandler processes orders for simple providers like Costco
// that don't have multi-delivery, gift cards, or other special handling.
// It matches orders to transactions by total amount and applies categorization.
type SimpleHandler struct {
	matcher  *matcher.Matcher
	splitter CategorySplitter
	monarch  MonarchClient
	syncMeta SyncMetadataConfig
	logger   *slog.Logger
	reviewer
}

// SetSyncMetadata configures NeedsReview and optional sync-tag behavior.
func (h *SimpleHandler) SetSyncMetadata(cfg SyncMetadataConfig) {
	h.syncMeta = cfg
}

// NewSimpleHandler creates a new simple order handler
func NewSimpleHandler(
	matcher *matcher.Matcher,
	splitter CategorySplitter,
	monarch MonarchClient,
	logger *slog.Logger,
) *SimpleHandler {
	return &SimpleHandler{
		matcher:  matcher,
		splitter: splitter,
		monarch:  monarch,
		logger:   logger,
	}
}

// ProcessOrder processes a simple order by matching to a transaction and applying splits
func (h *SimpleHandler) ProcessOrder(
	ctx context.Context,
	order providers.Order,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (*ProcessResult, error) {
	if foreign, ok := providers.AsForeignOrder(order); ok {
		return h.processForeignOrder(ctx, foreign, monarchTxns, usedTxnIDs, catCategories, monarchCategories, dryRun)
	}
	result := &ProcessResult{}

	// Step 1: Match transaction using order total
	monarchTxns, matchResult, err := h.matchOrder(order, monarchTxns, usedTxnIDs)
	if err != nil {
		return nil, fmt.Errorf("matching error: %w", err)
	}

	if matchResult == nil {
		diagnostics := BuildMatchDiagnostics(order.GetID(), order.GetDate(), order.GetTotal(), monarchTxns, usedTxnIDs)
		result.MatchDiagnosticsJSON = diagnostics
		result.ExpectedAmount = order.GetTotal()
		if reconciled := h.findAlreadySplitTransactions(order, monarchTxns, usedTxnIDs); len(reconciled) > 0 {
			for _, tx := range reconciled {
				usedTxnIDs[tx.ID] = true
			}
			result.Processed = true
			result.Transaction = reconciled[0]
			result.ReconciledTransactions = reconciled
			result.MonarchNotes = "Reconciled already-split Monarch transactions"
			h.logWarn("Order already appears split in Monarch",
				"order_id", order.GetID(),
				"transaction_count", len(reconciled),
				"expected_amount", order.GetTotal())
			return result, nil
		}

		result.Skipped = true
		result.SkipReason = "no matching transaction found"
		h.logWarn("No matching transaction found", "order_id", order.GetID())
		return result, nil
	}

	transaction := matchResult.Transaction
	usedTxnIDs[transaction.ID] = true

	h.logDebug("Matched transaction",
		"order_id", order.GetID(),
		"transaction_id", transaction.ID,
		"amount", math.Abs(transaction.Amount),
		"date_diff_days", matchResult.DateDiff,
	)
	return h.applyMatch(ctx, order, transaction, usedTxnIDs, catCategories, monarchCategories, dryRun, result)
}

// matchOrder finds the order's charge by amount and date. A numbered order
// takes the charge with its own number first, and never sees charges with
// another order's number, even when that order was not fetched in this run.
// It returns the transactions that the order may match.
func (h *SimpleHandler) matchOrder(
	order providers.Order,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
) ([]*monarch.Transaction, *matcher.MatchResult, error) {
	numbered, ok := order.(providers.NumberedOrder)
	if !ok {
		match, err := h.matcher.FindMatch(order, monarchTxns, usedTxnIDs)
		return monarchTxns, match, err
	}
	own := matcher.FindByOrderNumber(order.GetID(), monarchTxns, usedTxnIDs)
	if match, err := h.matcher.FindMatch(order, own, usedTxnIDs); err != nil || match != nil {
		return monarchTxns, match, err
	}
	eligible := matcher.WithoutOtherOrderNumbers(order.GetID(), numbered.OrderNumberPattern(), monarchTxns)
	match, err := h.matcher.FindMatch(order, eligible, usedTxnIDs)
	return eligible, match, err
}

// Skip reasons of foreign orders. The amount paid follows them.
const (
	SkipReasonNoForeignCharge       = "no transaction has this foreign order's number"
	SkipReasonSeveralForeignCharges = "several transactions have this foreign order's number"
	SkipReasonTinyForeignCharge     = "the charge for this foreign order is less than a cent per item"
)

// processForeignOrder matches the order by its number in the bank description,
// because the amount charged depends on the bank's exchange rate. It then
// converts the order to the amount charged.
func (h *SimpleHandler) processForeignOrder(
	ctx context.Context,
	order providers.ForeignOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (*ProcessResult, error) {
	skip := func(reason string) (*ProcessResult, error) {
		h.logWarn("Foreign order not matched", "order_id", order.GetID(), "paid", order.ForeignTotal(), "reason", reason)
		return &ProcessResult{Skipped: true, SkipReason: reason}, nil
	}
	found := matcher.FindByOrderNumber(order.GetID(), monarchTxns, usedTxnIDs)
	// Even if this order has to wait, no other order may take its charges.
	for _, tx := range found {
		usedTxnIDs[tx.ID] = true
	}
	// The bank can still change the amount of a pending foreign charge.
	if slices.ContainsFunc(found, func(tx *monarch.Transaction) bool { return tx.Pending }) {
		return skip("payment pending")
	}
	switch len(found) {
	case 0:
		return skip(fmt.Sprintf("%s (paid %s)", SkipReasonNoForeignCharge, order.ForeignTotal()))
	case 1:
	default:
		return skip(fmt.Sprintf("%s (paid %s)", SkipReasonSeveralForeignCharges, order.ForeignTotal()))
	}

	transaction := found[0]
	// Some items would get no share of the charge, and their category a split of
	// zero.
	if !transaction.HasSplits && math.Round(math.Abs(transaction.Amount)*100) < float64(len(order.GetItems())) {
		return skip(fmt.Sprintf("%s (paid %s)", SkipReasonTinyForeignCharge, order.ForeignTotal()))
	}
	h.logDebug("Matched foreign order by its number",
		"order_id", order.GetID(),
		"transaction_id", transaction.ID,
		"paid", order.ForeignTotal(),
		"amount", math.Abs(transaction.Amount),
	)
	converted := order.WithCharge(math.Abs(transaction.Amount))
	result, err := h.applyMatch(ctx, converted, transaction, usedTxnIDs, catCategories, monarchCategories, dryRun, &ProcessResult{})
	if result != nil {
		result.ConvertedOrder = converted
	}
	return result, err
}

// applyMatch categorizes the order and updates its transaction.
func (h *SimpleHandler) applyMatch(
	ctx context.Context,
	order providers.Order,
	transaction *monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
	result *ProcessResult,
) (*ProcessResult, error) {
	// Step 2: Check if transaction already has splits
	if transaction.HasSplits {
		h.logDebug("Transaction already has splits", "transaction_id", transaction.ID)
		result.Transaction = transaction
		result.Skipped = true
		result.SkipReason = "transaction already has splits"
		return result, nil
	}

	// Step 3: Categorize and create splits
	splitRes, outcome, skip, err := h.splitForApply(ctx, h.splitter, order, transaction, catCategories, monarchCategories, ReviewKindOrder, dryRun)
	if err != nil {
		return nil, err
	}
	if skip != nil {
		releaseTransactions(usedTxnIDs, transaction)
		return skip, nil
	}
	result.Review = outcome

	result.Splits = splitRes.Splits
	result.CategorizedItems = splitRes.Items
	result.Categorizations = splitRes.Categorizations
	result.MatchedTransactionCount = 1

	// Step 4: Apply to Monarch
	if splitRes.Splits == nil {
		// Single category - update transaction category
		return h.applySingleCategory(ctx, order, transaction, splitRes.CategoryID, splitRes.CategoryName, splitRes.Notes, dryRun, result)
	}

	// Multiple categories - apply splits
	return h.applyMultiCategorySplits(ctx, order, transaction, splitRes.Splits, dryRun, result)
}

// applySingleCategory updates a transaction with a single category (no splits)
func (h *SimpleHandler) applySingleCategory(
	ctx context.Context,
	order providers.Order,
	transaction *monarch.Transaction,
	categoryID string,
	categoryName string,
	notes string,
	dryRun bool,
	result *ProcessResult,
) (*ProcessResult, error) {
	h.logDebug("Single category detected - updating transaction category", "order_id", order.GetID())

	// Populate audit trail fields
	result.CategoryID = categoryID
	result.MonarchNotes = notes
	if categoryName == "" {
		categoryName = extractCategoryNameFromNotes(notes)
	}
	result.CategoryName = categoryName

	if !dryRun {
		needsReview := ShouldReviewOrder(result.Categorizations, categoryID != "", h.syncMeta)
		params := &monarch.UpdateTransactionParams{
			Notes: &notes,
		}
		if categoryID != "" {
			params.CategoryID = &categoryID
		}
		if err := ApplySingleTransaction(ctx, h.monarch, transaction, params, needsReview, h.syncMeta, h.logger, order.GetID()); err != nil {
			return nil, fmt.Errorf("update transaction error: %w", err)
		}
		h.logDebug("Updated transaction category",
			"order_id", order.GetID(),
			"transaction_id", transaction.ID,
			"category_id", categoryID,
			"needs_review", needsReview)
	} else {
		h.logDebug("[DRY RUN] Would update transaction category",
			"order_id", order.GetID(),
			"category_id", categoryID)
	}

	result.Transaction = transaction
	result.Processed = true
	return result, nil
}

// applyMultiCategorySplits creates splits for a transaction with multiple categories
func (h *SimpleHandler) applyMultiCategorySplits(
	ctx context.Context,
	order providers.Order,
	transaction *monarch.Transaction,
	splits []*monarch.TransactionSplit,
	dryRun bool,
	result *ProcessResult,
) (*ProcessResult, error) {
	h.logDebug("Multiple categories detected - creating splits",
		"order_id", order.GetID(),
		"split_count", len(splits))

	// Log detailed split information
	for i, split := range splits {
		categoryName := ""
		if split.Category != nil {
			categoryName = split.Category.Name
		} else if colonIdx := strings.Index(split.Notes, ":"); colonIdx > 0 {
			categoryName = split.Notes[:colonIdx]
		}

		h.logDebug("Split details",
			"split_index", i+1,
			"category_id", split.CategoryID,
			"category_name", categoryName,
			"amount", split.Amount,
			"notes", split.Notes,
		)
	}

	if !dryRun {
		needsReview := ShouldReviewOrder(result.Categorizations, true, h.syncMeta)
		if err := ApplySplitTransaction(ctx, h.monarch, transaction, splits, needsReview, h.syncMeta, h.logger, order.GetID()); err != nil {
			return nil, fmt.Errorf("update splits error: %w", err)
		}
		h.logDebug("Applied splits",
			"order_id", order.GetID(),
			"transaction_id", transaction.ID,
			"split_count", len(splits),
			"needs_review", needsReview)
	} else {
		h.logDebug("[DRY RUN] Would apply splits",
			"order_id", order.GetID(),
			"split_count", len(splits))
	}

	result.Transaction = transaction
	result.Processed = true
	return result, nil
}

func (h *SimpleHandler) findAlreadySplitTransactions(order providers.Order, txns []*monarch.Transaction, usedTxnIDs map[string]bool) []*monarch.Transaction {
	matches, err := h.matcher.FindSubsetByTotal(order, txns, usedTxnIDs)
	if err != nil || len(matches) < 2 {
		return nil
	}
	if !notesMatchOrderItems(matches, order.GetItems()) {
		return nil
	}
	return matches
}

func notesMatchOrderItems(txns []*monarch.Transaction, items []providers.OrderItem) bool {
	if len(items) == 0 {
		return false
	}

	notes := strings.Builder{}
	for _, tx := range txns {
		notes.WriteString(" ")
		notes.WriteString(strings.ToUpper(tx.Notes))
	}
	joinedNotes := notes.String()
	if strings.TrimSpace(joinedNotes) == "" {
		return false
	}

	matches := 0
	for _, item := range items {
		name := strings.ToUpper(strings.TrimSpace(item.GetName()))
		if len(name) < 4 {
			continue
		}
		if strings.Contains(joinedNotes, name) {
			matches++
		}
	}
	return matches >= 1
}

// Nil-safe logging helpers
func (h *SimpleHandler) logDebug(msg string, args ...any) {
	if h.logger != nil {
		h.logger.Debug(msg, args...)
	}
}

func (h *SimpleHandler) logWarn(msg string, args ...any) {
	if h.logger != nil {
		h.logger.Warn(msg, args...)
	}
}
