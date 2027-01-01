package domain

import "math"

// calcMonthlyPayment は元利均等返済の月次返済額を計算する
// P: 元金, annualRate: 年利, years: 返済年数
func calcMonthlyPayment(principal, annualRate float64, years int) float64 {
	if principal <= 0 || years <= 0 {
		return 0
	}
	if annualRate == 0 {
		return principal / float64(years*12)
	}
	r := annualRate / 12
	n := float64(years * 12)
	return principal * r * math.Pow(1+r, n) / (math.Pow(1+r, n) - 1)
}

// calcYearlyLoanComponents は1年分の利息・元金返済額を計算する
// 最終月で月次返済額が残高を超える場合は残高のみを元金返済として扱い、誤差を防ぐ
func calcYearlyLoanComponents(balance, annualRate, monthlyPayment float64) (interest, principal float64) {
	if annualRate == 0 {
		if monthlyPayment*12 > balance {
			return 0, balance
		}
		return 0, monthlyPayment * 12
	}
	r := annualRate / 12
	remaining := balance
	for range 12 {
		if remaining <= 0 {
			break
		}
		monthInterest := remaining * r
		monthPrincipal := monthlyPayment - monthInterest
		// 最終月: 残高が月次元金返済より少ない場合は残高のみ返済
		if monthPrincipal > remaining {
			monthPrincipal = remaining
		}
		interest += monthInterest
		principal += monthPrincipal
		remaining -= monthPrincipal
	}
	return interest, principal
}

// calcYearlyLoanComponentsEqualPrincipal は元金均等返済における1年分の利息・元金返済額を計算する。
// monthlyPrincipal: 毎月の固定元金返済額（= 元本 / 総返済回数）
func calcYearlyLoanComponentsEqualPrincipal(balance, annualRate, monthlyPrincipal float64) (interest, principal float64) {
	r := annualRate / 12
	remaining := balance
	for range 12 {
		if remaining <= 0 {
			break
		}
		mp := monthlyPrincipal
		if mp > remaining {
			mp = remaining
		}
		interest += remaining * r
		principal += mp
		remaining -= mp
	}
	return interest, principal
}

// resolveRateForYear は基準金利・変動スケジュール・ストレスΔから指定年の実効金利を返す。
// 変動金利スケジュールが設定されている場合、スケジュールで指定された絶対金利に
// rateDelta（ストレスΔ）を上乗せした値が実効金利となる。
// 例: schedule で 3年目から 2.0%、rateDelta=+1% → 3年目以降の実効金利は 3.0%
// schedule が空の場合は baseRate + rateDelta を返す（固定金利）。
func resolveRateForYear(baseRate, rateDelta float64, schedule []RateAdjustment, year int) float64 {
	rate := baseRate
	for _, adj := range schedule {
		if year >= adj.AfterYear {
			rate = adj.Rate
		}
	}
	return rate + rateDelta
}
