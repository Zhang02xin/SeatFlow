package handler

import (
	"math"
	"testing"
)

func TestRecommendationOptions(t *testing.T) {
	for _, q := range []string{"", "count=0", "count=9", "count=1&count=2", "count=1&budget_minor=0.01", "count=1&budget_minor=-1", "count=1&budget_minor=18446744073709551616", "count=2&preference=unknown", "count=2&together=0", "count=2&zone=X", "count=2&section=%FF"} {
		if _, err := recommendationOptions(q); err == nil {
			t.Errorf("应拒绝 %s", q)
		}
	}
	opts, err := recommendationOptions("count=8")
	if err != nil || opts.Budget != math.MaxUint64 || !opts.Together || opts.Preference != "balanced" {
		t.Fatal(opts, err)
	}
	opts, err = recommendationOptions("count=1&budget_minor=0&together=false&section=B")
	if err != nil || opts.Budget != 0 || opts.Together || opts.Section != "B" {
		t.Fatal(opts, err)
	}
}
