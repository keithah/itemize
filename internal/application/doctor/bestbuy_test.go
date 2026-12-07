package doctor

import (
	"context"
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
	assert.Equal(t, DefaultTimeout, providerTimeout(targets.ProviderBestBuy, DefaultTimeout), "an explicit -timeout wins")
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
	assert.Equal(t, map[string]string{"bestbuy": "", "costco": ""}, timeouts(time.Second))
}
