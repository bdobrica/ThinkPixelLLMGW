package httpapi

import (
	"math"
	"testing"

	"llm_gateway/internal/models"
)

func TestApplyMonthlyBudgetUSD_UpdatesNanoUSDAndValidates(t *testing.T) {
	oldBudget := models.MustNanoUSD(25.0)
	oldUSD := 25.0
	apiKey := &models.APIKey{
		MonthlyBudgetNanoUSD: &oldBudget,
		MonthlyBudgetUSD:     &oldUSD,
	}

	newUSD := 100.50
	if err := applyMonthlyBudgetUSD(apiKey, &newUSD); err != nil {
		t.Fatalf("applyMonthlyBudgetUSD failed: %v", err)
	}
	if apiKey.MonthlyBudgetNanoUSD == nil || *apiKey.MonthlyBudgetNanoUSD != models.MustNanoUSD(100.50) {
		t.Fatalf("MonthlyBudgetNanoUSD = %v, want %d", apiKey.MonthlyBudgetNanoUSD, models.MustNanoUSD(100.50))
	}
	if apiKey.MonthlyBudgetUSD == nil || *apiKey.MonthlyBudgetUSD != 100.50 {
		t.Fatalf("MonthlyBudgetUSD = %v, want 100.50", apiKey.MonthlyBudgetUSD)
	}

	for _, invalid := range []float64{-1.0, math.NaN(), math.Inf(1)} {
		val := invalid
		if err := applyMonthlyBudgetUSD(&models.APIKey{}, &val); err == nil {
			t.Fatalf("expected error for invalid budget %v", invalid)
		}
	}
}
