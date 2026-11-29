package rrtemporal

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigInitDefault_Lambda(t *testing.T) {
	cases := []struct {
		name   string
		lambda Lambda
		err    string
	}{
		{
			name:   "negative graceful timeout with omitted shutdown buffer",
			lambda: Lambda{GracefulTimeout: -2 * time.Second},
			err:    "temporal.lambda.graceful_timeout must not be negative",
		},
		{
			name:   "negative graceful timeout with negative shutdown buffer",
			lambda: Lambda{GracefulTimeout: -5 * time.Second, ShutdownBuffer: -1 * time.Second},
			err:    "temporal.lambda.graceful_timeout must not be negative",
		},
		{
			name:   "negative shutdown buffer with default graceful timeout",
			lambda: Lambda{ShutdownBuffer: -1 * time.Second},
			err:    "temporal.lambda.shutdown_buffer must not be negative",
		},
		{
			name:   "shutdown buffer equal to graceful timeout",
			lambda: Lambda{GracefulTimeout: 5 * time.Second, ShutdownBuffer: 5 * time.Second},
			err:    "temporal.lambda.shutdown_buffer (5s) must exceed temporal.lambda.graceful_timeout (5s)",
		},
		{
			name:   "shutdown buffer smaller than graceful timeout",
			lambda: Lambda{GracefulTimeout: 6 * time.Second, ShutdownBuffer: 4 * time.Second},
			err:    "temporal.lambda.shutdown_buffer (4s) must exceed temporal.lambda.graceful_timeout (6s)",
		},
		{
			name:   "shutdown buffer smaller than default graceful timeout",
			lambda: Lambda{ShutdownBuffer: 4 * time.Second},
			err:    "temporal.lambda.shutdown_buffer (4s) must exceed temporal.lambda.graceful_timeout (5s)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Lambda: tc.lambda}

			err := cfg.InitDefault()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.err)
		})
	}
}

func TestConfigInitDefault_LambdaValid(t *testing.T) {
	cases := []struct {
		name             string
		lambda           Lambda
		expectedGraceful time.Duration
		expectedBuffer   time.Duration
	}{
		{
			name:             "all defaults",
			lambda:           Lambda{},
			expectedGraceful: 5 * time.Second,
			expectedBuffer:   6 * time.Second,
		},
		{
			name:             "custom graceful timeout derives shutdown buffer",
			lambda:           Lambda{GracefulTimeout: 10 * time.Second},
			expectedGraceful: 10 * time.Second,
			expectedBuffer:   11 * time.Second,
		},
		{
			name:             "explicit valid pair",
			lambda:           Lambda{GracefulTimeout: 3 * time.Second, ShutdownBuffer: 8 * time.Second},
			expectedGraceful: 3 * time.Second,
			expectedBuffer:   8 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Lambda: tc.lambda}

			require.NoError(t, cfg.InitDefault())
			assert.Equal(t, tc.expectedGraceful, cfg.Lambda.GracefulTimeout)
			assert.Equal(t, tc.expectedBuffer, cfg.Lambda.ShutdownBuffer)
		})
	}
}
