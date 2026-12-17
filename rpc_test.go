package rrtemporal

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	sdktemporal "go.temporal.io/sdk/temporal"
)

func TestHeartbeatResponseServerCancel(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(sdktemporal.NewCanceledError())

	require.Equal(t, RecordHeartbeatResponse{Canceled: true}, heartbeatResponse(ctx))
}

func TestHeartbeatResponseActivityNotFound(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(serviceerror.NewNotFound("activity not found"))

	require.Equal(t, RecordHeartbeatResponse{Canceled: true, Error: "activity not found"}, heartbeatResponse(ctx))
}
