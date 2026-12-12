package ledger

import (
	"errors"
	"testing"

	"github.com/shopspring/decimal"
)

func TestValidateBalancedEntries(t *testing.T) {
	t.Run("accepts balanced 3-way EMI journal", func(t *testing.T) {
		total, err := ValidateBalancedEntries([]EntryInput{
			{AccountCode: AccountPlatformCash, EntryType: EntryDebit, Amount: decimal.RequireFromString("16249.00")},
			{AccountCode: "LOAN_PRINCIPAL_RECEIVABLE:1", EntryType: EntryCredit, Amount: decimal.RequireFromString("11878.17")},
			{AccountCode: AccountInterestIncome, EntryType: EntryCredit, Amount: decimal.RequireFromString("4370.83")},
		})
		if err != nil {
			t.Fatalf("expected balanced journal to succeed, got %v", err)
		}
		if !total.Equal(decimal.RequireFromString("16249.00")) {
			t.Fatalf("expected total 16249.00, got %s", total)
		}
	})

	t.Run("rejects unbalanced journal", func(t *testing.T) {
		_, err := ValidateBalancedEntries([]EntryInput{
			{AccountCode: AccountPlatformCash, EntryType: EntryDebit, Amount: decimal.RequireFromString("100.00")},
			{AccountCode: AccountInterestIncome, EntryType: EntryCredit, Amount: decimal.RequireFromString("99.99")},
		})
		if !errors.Is(err, ErrUnbalancedJournal) {
			t.Fatalf("expected ErrUnbalancedJournal, got %v", err)
		}
	})

	t.Run("rejects non-positive amounts", func(t *testing.T) {
		_, err := ValidateBalancedEntries([]EntryInput{
			{AccountCode: AccountPlatformCash, EntryType: EntryDebit, Amount: decimal.Zero},
			{AccountCode: AccountInterestIncome, EntryType: EntryCredit, Amount: decimal.Zero},
		})
		if !errors.Is(err, ErrInvalidEntryAmt) {
			t.Fatalf("expected ErrInvalidEntryAmt, got %v", err)
		}
	})
}
