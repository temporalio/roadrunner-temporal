package tests

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeRuntimeAPI implements the AWS Lambda Runtime API endpoints needed to drive
// aws-lambda-go one invocation at a time and capture each response or error.
type fakeRuntimeAPI struct {
	server   *httptest.Server
	pending  chan *invocation
	inFlight atomic.Pointer[invocation]
	counter  atomic.Int64
}

type invocationResult struct {
	failed bool
	body   string
}

type invocation struct {
	deadline time.Time
	answered chan invocationResult
}

func startFakeRuntimeAPI(t *testing.T) *fakeRuntimeAPI {
	t.Helper()

	api := &fakeRuntimeAPI{pending: make(chan *invocation)}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /2018-06-01/runtime/invocation/next", api.next)
	mux.HandleFunc("POST /2018-06-01/runtime/invocation/{id}/response", api.response)
	mux.HandleFunc("POST /2018-06-01/runtime/invocation/{id}/error", api.invokeError)

	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	api.server = &httptest.Server{
		Listener: listener,
		Config:   &http.Server{Handler: mux, ReadHeaderTimeout: time.Minute},
	}
	// Keep the server open until test process exit because aws-lambda-go calls
	// log.Fatalf when the /next long-poll fails.
	api.server.Start()

	t.Setenv("AWS_LAMBDA_RUNTIME_API", strings.TrimPrefix(api.server.URL, "http://"))

	return api
}

func (api *fakeRuntimeAPI) next(w http.ResponseWriter, r *http.Request) {
	var current *invocation

	select {
	case current = <-api.pending:
	case <-r.Context().Done():
		return
	}

	api.inFlight.Store(current)

	w.Header().Set("Lambda-Runtime-Aws-Request-Id", fmt.Sprintf("req-%d", api.counter.Add(1)))
	w.Header().Set("Lambda-Runtime-Deadline-Ms", fmt.Sprintf("%d", current.deadline.UnixMilli()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{}`))
}

func (api *fakeRuntimeAPI) response(w http.ResponseWriter, r *http.Request) {
	api.finish(w, r, false)
}

func (api *fakeRuntimeAPI) invokeError(w http.ResponseWriter, r *http.Request) {
	api.finish(w, r, true)
}

func (api *fakeRuntimeAPI) finish(w http.ResponseWriter, r *http.Request, failed bool) {
	body, _ := io.ReadAll(r.Body)
	w.WriteHeader(http.StatusAccepted)

	if current := api.inFlight.Swap(nil); current != nil {
		current.answered <- invocationResult{failed: failed, body: string(body)}
		close(current.answered)
	}
}

// invoke sends one invocation to the runtime and returns a channel that receives its result.
func (api *fakeRuntimeAPI) invoke(t *testing.T, budget time.Duration) <-chan invocationResult {
	t.Helper()

	current := &invocation{
		deadline: time.Now().Add(budget),
		answered: make(chan invocationResult, 1),
	}

	select {
	case api.pending <- current:
	case <-time.After(time.Second * 10):
		t.Fatal("the runtime never polled for the next invocation")
	}

	return current.answered
}

const answerTimeout = time.Minute

func awaitAnswer(t *testing.T, answered <-chan invocationResult) invocationResult {
	t.Helper()

	select {
	case res := <-answered:
		return res
	case <-time.After(answerTimeout):
		t.Fatalf("the invocation was not answered within %s", answerTimeout)
		return invocationResult{}
	}
}
