package finance

import (
	"errors"
	"math"
	"time"

	"github.com/shopspring/decimal"
)

// Installment represents a single row in a reducing-balance EMI amortization schedule.
type Installment struct {
	InstallmentNo      int             `json:"installment_no"`
	DueDate            time.Time       `json:"due_date"`
	OpeningBalance     decimal.Decimal `json:"opening_balance"`
	EMIAmount          decimal.Decimal `json:"emi_amount"`
	PrincipalComponent decimal.Decimal `json:"principal_component"`
	InterestComponent  decimal.Decimal `json:"interest_component"`
	ClosingBalance     decimal.Decimal `json:"closing_balance"`
}

// ScheduleSummary aggregates totals across an amortization schedule.
type ScheduleSummary struct {
	MonthlyEMI    decimal.Decimal `json:"monthly_emi"`
	TotalInterest decimal.Decimal `json:"total_interest"`
	TotalPayable  decimal.Decimal `json:"total_payable"`
	Installments  []Installment   `json:"installments"`
}

var (
	ErrInvalidPrincipal = errors.New("principal amount must be positive")
	ErrInvalidTenure    = errors.New("tenure months must be positive")
	ErrInvalidRate      = errors.New("annual interest rate cannot be negative")
)

// GenerateSchedule computes a reducing-balance EMI amortization schedule using exact
// decimal arithmetic. The final installment absorbs any fractional paisa drift so that
// SUM(principal_component) == principal and final closing_balance == 0.00.
func GenerateSchedule(
	principal decimal.Decimal,
	annualRatePct decimal.Decimal,
	tenureMonths int,
	disbursalDate time.Time,
) (*ScheduleSummary, error) {
	principal = principal.Round(2)
	if !principal.IsPositive() {
		return nil, ErrInvalidPrincipal
	}
	if tenureMonths <= 0 {
		return nil, ErrInvalidTenure
	}
	if annualRatePct.IsNegative() {
		return nil, ErrInvalidRate
	}

	twelveHundred := decimal.NewFromInt(1200)
	monthlyRate := annualRatePct.DivRound(twelveHundred, 12)

	var baseEMI decimal.Decimal
	if monthlyRate.IsZero() {
		baseEMI = principal.DivRound(decimal.NewFromInt(int64(tenureMonths)), 2)
	} else {
		// Compute (1 + r)^n with high precision via float64 pow then convert back to decimal
		rFloat, _ := monthlyRate.Float64()
		factorFloat := math.Pow(1+rFloat, float64(tenureMonths))
		factor := decimal.NewFromFloat(factorFloat)
		numerator := principal.Mul(monthlyRate).Mul(factor)
		denominator := factor.Sub(decimal.NewFromInt(1))
		baseEMI = numerator.DivRound(denominator, 2)
	}

	installments := make([]Installment, 0, tenureMonths)
	balance := principal
	totalInterest := decimal.Zero
	totalPayable := decimal.Zero

	for i := 1; i <= tenureMonths; i++ {
		dueDate := addMonthsClamped(disbursalDate, i)
		opening := balance
		interest := opening.Mul(monthlyRate).Round(2)

		var principalComp decimal.Decimal
		var emiAmt decimal.Decimal

		if i == tenureMonths {
			// Final installment settles exact remaining principal to eliminate rounding drift
			principalComp = opening
			emiAmt = principalComp.Add(interest).Round(2)
		} else {
			principalComp = baseEMI.Sub(interest).Round(2)
			if principalComp.GreaterThan(opening) {
				principalComp = opening
				emiAmt = principalComp.Add(interest).Round(2)
			} else {
				emiAmt = baseEMI
			}
		}

		closing := opening.Sub(principalComp).Round(2)
		if closing.IsNegative() {
			closing = decimal.Zero
		}

		installments = append(installments, Installment{
			InstallmentNo:      i,
			DueDate:            dueDate,
			OpeningBalance:     opening,
			EMIAmount:          emiAmt,
			PrincipalComponent: principalComp,
			InterestComponent:  interest,
			ClosingBalance:     closing,
		})

		balance = closing
		totalInterest = totalInterest.Add(interest)
		totalPayable = totalPayable.Add(emiAmt)
	}

	return &ScheduleSummary{
		MonthlyEMI:    baseEMI,
		TotalInterest: totalInterest.Round(2),
		TotalPayable:  totalPayable.Round(2),
		Installments:  installments,
	}, nil
}

// addMonthsClamped adds N months to base while clamping to the last valid day of the target month
// (e.g., Jan 31 + 1 month -> Feb 28/29 instead of rolling into March).
func addMonthsClamped(base time.Time, months int) time.Time {
	y, m, d := base.Date()
	loc := base.Location()

	totalMonths := int(m) - 1 + months
	targetYear := y + totalMonths/12
	targetMonth := time.Month(totalMonths%12 + 1)

	// Day 0 of next month gives last day of targetMonth
	lastDay := time.Date(targetYear, targetMonth+1, 0, 0, 0, 0, 0, loc).Day()
	if d > lastDay {
		d = lastDay
	}

	return time.Date(targetYear, targetMonth, d, 0, 0, 0, 0, loc)
}
