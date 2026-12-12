package finance

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestGenerateSchedule_ExactPrincipalReconciliation(t *testing.T) {
	cases := []struct {
		name      string
		principal string
		rate      string
		tenure    int
	}{
		{"Personal Loan 5L @ 10.49% 36m", "500000.00", "10.49", 36},
		{"Travel Loan 75k @ 12.50% 18m", "75000.00", "12.50", 18},
		{"Zero Interest 1L @ 0% 12m", "100000.00", "0.00", 12},
		{"Odd Principal 123456.78 @ 14.35% 24m", "123456.78", "14.35", 24},
	}

	disbursal := time.Date(2026, time.January, 31, 0, 0, 0, 0, time.UTC)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := decimal.RequireFromString(tc.principal)
			r := decimal.RequireFromString(tc.rate)

			summary, err := GenerateSchedule(p, r, tc.tenure, disbursal)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(summary.Installments) != tc.tenure {
				t.Fatalf("expected %d installments, got %d", tc.tenure, len(summary.Installments))
			}

			sumPrincipal := decimal.Zero
			sumInterest := decimal.Zero
			sumEMI := decimal.Zero

			for i, inst := range summary.Installments {
				if inst.InstallmentNo != i+1 {
					t.Errorf("expected installment_no %d, got %d", i+1, inst.InstallmentNo)
				}
				if !inst.PrincipalComponent.Add(inst.InterestComponent).Equal(inst.EMIAmount) {
					t.Errorf("installment %d: principal(%s) + interest(%s) != emi(%s)",
						inst.InstallmentNo, inst.PrincipalComponent, inst.InterestComponent, inst.EMIAmount)
				}
				sumPrincipal = sumPrincipal.Add(inst.PrincipalComponent)
				sumInterest = sumInterest.Add(inst.InterestComponent)
				sumEMI = sumEMI.Add(inst.EMIAmount)
			}

			if !sumPrincipal.Equal(p) {
				t.Errorf("principal mismatch: SUM(principal)=%s, expected=%s", sumPrincipal, p)
			}

			last := summary.Installments[len(summary.Installments)-1]
			if !last.ClosingBalance.IsZero() {
				t.Errorf("expected final closing balance 0.00, got %s", last.ClosingBalance)
			}

			if !sumPrincipal.Add(sumInterest).Equal(sumEMI) {
				t.Errorf("total reconciliation mismatch: %s + %s != %s", sumPrincipal, sumInterest, sumEMI)
			}
		})
	}
}

func TestAddMonthsClamped_MonthEnd(t *testing.T) {
	jan31 := time.Date(2026, time.January, 31, 0, 0, 0, 0, time.UTC)
	feb := addMonthsClamped(jan31, 1)
	if feb.Month() != time.February || feb.Day() != 28 {
		t.Fatalf("expected 2026-02-28, got %s", feb.Format("2006-01-02"))
	}

	mar := addMonthsClamped(jan31, 2)
	if mar.Month() != time.March || mar.Day() != 31 {
		t.Fatalf("expected 2026-03-31, got %s", mar.Format("2006-01-02"))
	}
}
