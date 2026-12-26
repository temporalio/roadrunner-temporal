package helpers

import (
	"context"
	"io"
	"net"
	"net/rpc"
	"testing"
	"time"

	protoApi "github.com/roadrunner-server/api-go/v6/temporal/v1"
	goridgeRpc "github.com/roadrunner-server/goridge/v4/pkg/rpc"
	"github.com/roadrunner-server/pool/v2/state/process"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
)

const (
	defaultRPCAddress string = "127.0.0.1:6001"
	download          string = "temporal.DownloadWorkflowHistory"
	replay            string = "temporal.ReplayFromJSON"
)

func callRPCWithError(ctx context.Context, address, method string, in, out any) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}

	c := rpc.NewClientWithCodec(goridgeRpc.NewClientCodec(conn))
	defer func() {
		_ = c.Close()
	}()

	return c.Call(method, in, out)
}

func callRPC(t *testing.T, address, method string, in, out any) {
	t.Helper()
	require.NoError(t, callRPCWithError(t.Context(), address, method, in, out))
}

// TryGetWorkers queries informer.Workers for the temporal plugin and returns any RPC error.
func TryGetWorkers(ctx context.Context) ([]process.State, error) {
	list := struct {
		Workers []process.State `json:"workers"`
	}{}

	if err := callRPCWithError(ctx, defaultRPCAddress, "informer.Workers", "temporal", &list); err != nil {
		return nil, err
	}

	return list.Workers, nil
}

// GetWorkers queries informer.Workers for the temporal plugin.
func GetWorkers(t *testing.T) []process.State {
	t.Helper()

	workers, err := TryGetWorkers(t.Context())
	require.NoError(t, err)
	return workers
}

// ResetWorkers triggers resetter.Reset for the temporal plugin.
func ResetWorkers(t *testing.T) {
	t.Helper()

	var ret bool
	callRPC(t, defaultRPCAddress, "resetter.Reset", "temporal", &ret)
	require.True(t, ret)
}

// GetActivities queries temporal.GetActivityNames over RPC.
func GetActivities(t *testing.T) []string {
	t.Helper()

	res := make([]string, 0, 10)
	callRPC(t, defaultRPCAddress, "temporal.GetActivityNames", true, &res)
	return res
}

// GetWorkflows queries temporal.GetWorkflowNames over RPC.
func GetWorkflows(t *testing.T) []string {
	t.Helper()

	res := make([]string, 0, 10)
	callRPC(t, defaultRPCAddress, "temporal.GetWorkflowNames", true, &res)
	return res
}

// GetNexusServices queries temporal.GetNexusServiceNames over RPC.
func GetNexusServices(t *testing.T) []string {
	t.Helper()

	var res []string
	callRPC(t, defaultRPCAddress, "temporal.GetNexusServiceNames", true, &res)
	return res
}

// GetStatsd returns the counters from the statsd admin port.
func GetStatsd(ctx context.Context) (string, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", "127.0.0.1:8126")
	if err != nil {
		return "", err
	}
	defer func() {
		_ = conn.Close()
	}()

	_, err = conn.Write([]byte("counters"))
	if err != nil {
		return "", err
	}

	_ = conn.SetReadDeadline(time.Now().Add(time.Second * 2))
	d, _ := io.ReadAll(conn)
	return string(d), nil
}

// DownloadWFHistory returns a subtest function that downloads workflow history to path over RPC.
func DownloadWFHistory(address, wid, rid, wname, path string) func(t *testing.T) {
	return func(t *testing.T) {
		req := &protoApi.ReplayRequest{
			SavePath: path,
			WorkflowType: &common.WorkflowType{
				Name: wname,
			},
			WorkflowExecution: &common.WorkflowExecution{
				WorkflowId: wid,
				RunId:      rid,
			},
		}
		resp := &protoApi.ReplayResponse{}
		callRPC(t, address, download, req, resp)
		require.Zero(t, resp.GetStatus().GetCode(), resp.GetStatus().GetMessage())
	}
}

// ReplayFromJSON returns a subtest function that replays a saved workflow history JSON file over RPC.
func ReplayFromJSON(address, path, wname string) func(t *testing.T) {
	return func(t *testing.T) {
		req := &protoApi.ReplayRequest{
			SavePath: path,
			WorkflowType: &common.WorkflowType{
				Name: wname,
			},
		}
		resp := &protoApi.ReplayResponse{}
		callRPC(t, address, replay, req, resp)
		require.Zero(t, resp.GetStatus().GetCode(), resp.GetStatus().GetMessage())
	}
}
