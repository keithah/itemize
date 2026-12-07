package matcher

import (
	"regexp"
	"testing"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
)

func TestFindByOrderNumber(t *testing.T) {
	const id = "00-00000-00001"
	tests := []struct {
		name string
		tx   *monarch.Transaction
		want bool
	}{
		{"eBay's format", &monarch.Transaction{Amount: -5, PlaidName: "eBay O*00-00000-00001"}, true},
		{"text after it", &monarch.Transaction{Amount: -5, PlaidName: "EBAY O*00-00000-00001 SAN JOSE CA"}, true},
		{"no hyphens", &monarch.Transaction{Amount: -5, PlaidName: "EBAY O*000000000001"}, true},
		{"in the merchant name", &monarch.Transaction{Amount: -5, Merchant: &monarch.Merchant{Name: "eBay O*00-00000-00001"}}, true},
		{"another order", &monarch.Transaction{Amount: -5, PlaidName: "eBay O*00-00000-00002"}, false},
		{"longer number", &monarch.Transaction{Amount: -5, PlaidName: "eBay O*00-00000-000012"}, false},
		{"number before it", &monarch.Transaction{Amount: -5, PlaidName: "eBay O*100-00000-00001"}, false},
		{"cut off", &monarch.Transaction{Amount: -5, PlaidName: "eBay O*00-00000-0000"}, false},
		{"foreign transaction fee", &monarch.Transaction{Amount: -2, PlaidName: "FOREIGN TRANSACTION FEE eBay O*00-00000-00001"}, false},
		{"abbreviated fee", &monarch.Transaction{Amount: -2, PlaidName: "INTL TXN FEE EBAY O*00-00000-00001"}, false},
		{"fee named by the merchant", &monarch.Transaction{Amount: -2, PlaidName: "eBay O*00-00000-00001", Merchant: &monarch.Merchant{Name: "Foreign Transaction Fee eBay"}}, false},
		{"cut-off fee", &monarch.Transaction{Amount: -2, PlaidName: "FOREIGN TRANS EBAY O*00-00000-00001"}, false},
		{"word that contains fee", &monarch.Transaction{Amount: -5, PlaidName: "COFFEE SHOP eBay O*00-00000-00001"}, true},
		{"refund", &monarch.Transaction{Amount: 5, PlaidName: "eBay O*00-00000-00001"}, false},
		{"used", &monarch.Transaction{ID: "used", Amount: -5, PlaidName: "eBay O*00-00000-00001"}, false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FindByOrderNumber(id, []*monarch.Transaction{tt.tx}, map[string]bool{"used": true})
			assert.Equal(t, tt.want, len(got) == 1)
		})
	}
	assert.Empty(t, FindByOrderNumber("", []*monarch.Transaction{{Amount: -5, PlaidName: "eBay"}}, nil))
}

func TestWithoutOtherOrderNumbers(t *testing.T) {
	const id = "00-00000-00001"
	pattern := regexp.MustCompile(`\d{2}-?\d{5}-?\d{5}`)
	txns := []*monarch.Transaction{
		{ID: "own", PlaidName: "eBay O*00-00000-00001"},
		{ID: "own-no-hyphens", PlaidName: "EBAY O*000000000001"},
		{ID: "no-number", PlaidName: "EBAY INC"},
		{ID: "other", PlaidName: "eBay O*00-00000-00002"},
		{ID: "other-no-hyphens", PlaidName: "EBAY O*000000000002"},
		{ID: "other-in-merchant", Merchant: &monarch.Merchant{Name: "eBay O*00-00000-00003"}},
		{ID: "longer-digits", PlaidName: "EBAY 1234567890123456"},
	}
	var kept []string
	for _, tx := range WithoutOtherOrderNumbers(id, pattern, txns) {
		kept = append(kept, tx.ID)
	}
	assert.Equal(t, []string{"own", "own-no-hyphens", "no-number", "longer-digits"}, kept)
	assert.Len(t, WithoutOtherOrderNumbers(id, nil, txns), len(txns), "no pattern keeps everything")
}
