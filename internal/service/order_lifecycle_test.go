package service

import (
	"errors"
	"testing"
)

func TestOrderTerminalActions(t *testing.T) {
	for _, tc := range []struct {
		status, target string
		want           error
	}{
		{paid, paid, nil}, {paid, cancelled, ErrOrderStateConflict}, {paid, expired, nil},
		{cancelled, paid, ErrOrderStateConflict}, {cancelled, cancelled, nil}, {cancelled, expired, nil},
		{expired, paid, ErrOrderExpired}, {expired, cancelled, ErrOrderExpired}, {expired, expired, nil},
	} {
		if err := terminalOrderResult(tc.status, tc.target); !errors.Is(err, tc.want) {
			t.Errorf("%s → %s: 预期 %v，实际 %v", tc.status, tc.target, tc.want, err)
		}
	}
}
