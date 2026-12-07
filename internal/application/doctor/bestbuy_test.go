package doctor

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// Best Buy can take almost a minute to renew an older sign-in, and a check that
// is cut short would never complete it.
func TestProviderTimeout(t *testing.T) {
	assert.Equal(t, DefaultTimeout, providerTimeout(targets.ProviderWalmart, 0))
	assert.Equal(t, 150*time.Second, providerTimeout(targets.ProviderBestBuy, 0))
	assert.Equal(t, 150*time.Second, providerTimeout(targets.ProviderBestBuy, DefaultTimeout), "a shorter -timeout would cut off a renewal")
	assert.Equal(t, 5*time.Minute, providerTimeout(targets.ProviderBestBuy, 5*time.Minute), "a longer -timeout wins")
	assert.Equal(t, time.Second, providerTimeout(targets.ProviderWalmart, time.Second))
}

// Best Buy's checker names a fix only if a new sign-in helps.
func TestRunProviderCheck_BestBuyWithoutFix(t *testing.T) {
	check := func(provider string) CheckResult {
		deps := Deps{CheckProvider: func(context.Context, *config.Config, targets.Target, bool) ProviderOutcome {
			return ProviderOutcome{Status: StatusFail, Detail: "server error"}
		}}
		return runProviderCheck(context.Background(), &config.Config{}, deps, targets.Target{Provider: provider, Configured: true}, false, time.Minute)
	}
	assert.Empty(t, check(targets.ProviderBestBuy).Fix)
	assert.NotEmpty(t, check(targets.ProviderCostco).Fix)
}

func TestRun_ReportsBestBuyTimeout(t *testing.T) {
	deps := Deps{
		Discover: func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{HasBestBuy: true, HasCostco: true}, nil
		},
		CheckProvider: func(context.Context, *config.Config, targets.Target, bool) ProviderOutcome {
			return ProviderOutcome{Status: StatusOK}
		},
	}
	timeouts := func(requested time.Duration) map[string]string {
		filter, err := targets.ParseFilter("bestbuy,costco", "", true)
		assert.NoError(t, err)
		report, err := Run(context.Background(), config.LoadFromEnv(), deps, Options{Filter: filter, Timeout: requested})
		assert.NoError(t, err)
		got := map[string]string{}
		for _, check := range report.Checks {
			got[check.Key] = check.Timeout
		}
		return got
	}
	assert.Equal(t, map[string]string{"bestbuy": "2m30s", "costco": ""}, timeouts(0))
	assert.Equal(t, map[string]string{"bestbuy": "2m30s", "costco": ""}, timeouts(time.Second))
	assert.Equal(t, map[string]string{"bestbuy": "", "costco": ""}, timeouts(5*time.Minute))
}

// A check that times out must still get to finish, so that Best Buy's browser
// closes and saves the sign-in before the process exits.
func TestRunProviderCheck_WaitsForCheckToStopAfterTimeout(t *testing.T) {
	var stopped atomic.Bool
	deps := Deps{CheckProvider: func(ctx context.Context, _ *config.Config, _ targets.Target, _ bool) ProviderOutcome {
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // closing the browser
		stopped.Store(true)
		return ProviderOutcome{Status: StatusFail, Detail: "canceled"}
	}}
	res := runProviderCheck(context.Background(), &config.Config{}, deps, targets.Target{Provider: targets.ProviderBestBuy, Configured: true}, false, 10*time.Millisecond)
	assert.True(t, stopped.Load(), "returned before the check stopped")
	assert.Equal(t, StatusFail, res.Status)
	assert.Contains(t, res.Detail, "timed out")
}

// A Best Buy check that ignores cancellation must not hang doctor.
func TestRunProviderCheck_GivesUpOnCheckThatNeverStops(t *testing.T) {
	old := checkStopGrace
	checkStopGrace = 20 * time.Millisecond
	t.Cleanup(func() { checkStopGrace = old })
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	deps := Deps{CheckProvider: func(context.Context, *config.Config, targets.Target, bool) ProviderOutcome {
		<-block
		return ProviderOutcome{Status: StatusOK}
	}}
	done := make(chan CheckResult, 1)
	go func() {
		done <- runProviderCheck(context.Background(), &config.Config{}, deps, targets.Target{Provider: targets.ProviderBestBuy, Configured: true}, false, 10*time.Millisecond)
	}()
	select {
	case res := <-done:
		assert.Equal(t, StatusFail, res.Status)
	case <-time.After(5 * time.Second):
		t.Fatal("runProviderCheck hung on a check that never stops")
	}
}
