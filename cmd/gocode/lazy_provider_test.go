package main

import (
	"errors"
	"testing"
	"time"
)

// The provider cache used to be permanent: the first resolution, error
// included, served every later request. These are the cases that have to
// invalidate it.
func TestResolvedProviderFreshness(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	cases := []struct {
		name         string
		cached       resolvedProvider
		identity     string
		needsRefresh bool
		want         bool
	}{
		{name: "same credential", cached: resolvedProvider{at: old, credential: "k1"}, identity: "k1", want: true},
		{name: "credential changed", cached: resolvedProvider{at: now, credential: "k1"}, identity: "k2", want: false},
		{name: "signed in since", cached: resolvedProvider{at: now, err: errors.New("no key")}, identity: "k1", want: false},
		{name: "signed out since", cached: resolvedProvider{at: now, credential: "k1"}, identity: "", want: false},
		{name: "recent error", cached: resolvedProvider{at: now, err: errors.New("dns")}, want: true},
		{name: "stale error", cached: resolvedProvider{at: old, err: errors.New("dns")}, want: false},
		{name: "token due, just tried", cached: resolvedProvider{at: now, credential: "k1"}, identity: "k1", needsRefresh: true, want: true},
		{name: "token due, tried a while ago", cached: resolvedProvider{at: old, credential: "k1"}, identity: "k1", needsRefresh: true, want: false},
	}
	for _, tc := range cases {
		if got := tc.cached.fresh(tc.identity, tc.needsRefresh); got != tc.want {
			t.Errorf("%s: fresh = %v, want %v", tc.name, got, tc.want)
		}
	}
}
