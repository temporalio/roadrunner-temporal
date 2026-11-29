package tests

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tests/helpers"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/contrib/aws/s3driver"
	"go.temporal.io/sdk/contrib/aws/s3driver/awssdkv2"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/encoding/protojson"
)

const externalStorageReferenceType = "temporal.api.sdk.v1.ExternalStorageReference"

func Test_ExternalStorage_OffloadsAndResolvesPayloads(t *testing.T) {
	fakeS3 := newMemoryS3Server(t)
	t.Setenv("S3_ENDPOINT", fakeS3.URL)

	stopCh := make(chan struct{}, 1)
	wg := &sync.WaitGroup{}
	wg.Add(1)
	s := helpers.NewTestServerWithExternalStorage(t, stopCh, wg, "../configs/.rr-external-storage.yaml", externalStorage(t, fakeS3.URL))

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	// Large payload above payload_size_threshold is offloaded on client and worker boundaries.
	input := strings.Repeat("x", 4096)
	w, err := s.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: "default"}, "ExternalStorageWorkflow", input)
	require.NoError(t, err)

	var result string
	require.NoError(t, w.Get(ctx, &result))
	assert.Equal(t, "wf:act:"+input, result)

	assertHistoryReferences(t, ctx, s.Client, w, map[string]bool{
		"workflow input":  true,
		"activity input":  true,
		"activity result": true,
		"workflow result": true,
	})
	objectsAfterLarge := fakeS3.objectCount()
	assert.GreaterOrEqual(t, objectsAfterLarge, 3)

	historyPath := filepath.Join(t.TempDir(), "history.json")
	t.Run("downloadWFHistory", helpers.DownloadWFHistory("127.0.0.1:6001", w.GetID(), w.GetRunID(), "ExternalStorageWorkflow", historyPath))
	assertDownloadedHistoryReferences(t, historyPath, "aws.s3driver")
	t.Run("replayFromJSON", helpers.ReplayFromJSON("127.0.0.1:6001", historyPath, "ExternalStorageWorkflow"))

	// Small payload below payload_size_threshold stays inline and creates no new S3 objects.
	smallRun, err := s.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: "default"}, "ExternalStorageWorkflow", "small")
	require.NoError(t, err)

	var smallResult string
	require.NoError(t, smallRun.Get(ctx, &smallResult))
	assert.Equal(t, "wf:act:small", smallResult)

	assertHistoryReferences(t, ctx, s.Client, smallRun, map[string]bool{
		"workflow input":  false,
		"activity input":  false,
		"activity result": false,
		"workflow result": false,
	})
	assert.Equal(t, objectsAfterLarge, fakeS3.objectCount())

	stopCh <- struct{}{}
	wg.Wait()
	time.Sleep(time.Second)
}

func Test_ExternalStorage_CustomDriverPlugin(t *testing.T) {
	driverPlugin := helpers.NewTestStorageDriverPlugin()
	storage := converter.ExternalStorage{
		Drivers:              []converter.StorageDriver{driverPlugin.StorageDriver()},
		PayloadSizeThreshold: 1024,
	}

	stopCh := make(chan struct{}, 1)
	wg := &sync.WaitGroup{}
	wg.Add(1)
	s := helpers.NewTestServerWithExternalStorage(t, stopCh, wg, "../configs/.rr-external-storage-custom.yaml", storage, driverPlugin)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	input := strings.Repeat("y", 4096)
	w, err := s.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: "default"}, "ExternalStorageWorkflow", input)
	require.NoError(t, err)

	var result string
	require.NoError(t, w.Get(ctx, &result))
	assert.Equal(t, "wf:act:"+input, result)

	assertHistoryReferences(t, ctx, s.Client, w, map[string]bool{
		"workflow input":  true,
		"activity input":  true,
		"activity result": true,
		"workflow result": true,
	})
	assert.GreaterOrEqual(t, driverPlugin.ObjectCount(), 3)

	historyPath := filepath.Join(t.TempDir(), "history.json")
	t.Run("downloadWFHistory", helpers.DownloadWFHistory("127.0.0.1:6001", w.GetID(), w.GetRunID(), "ExternalStorageWorkflow", historyPath))
	assertDownloadedHistoryReferences(t, historyPath, "test.memory")
	t.Run("replayFromJSON", helpers.ReplayFromJSON("127.0.0.1:6001", historyPath, "ExternalStorageWorkflow"))

	stopCh <- struct{}{}
	wg.Wait()
	time.Sleep(time.Second)
}

func assertDownloadedHistoryReferences(t *testing.T, historyPath, driverName string) {
	t.Helper()

	raw, err := os.ReadFile(historyPath)
	require.NoError(t, err)

	var hist historypb.History
	require.NoError(t, protojson.Unmarshal(raw, &hist))

	var foundDriver bool
	assertEventReferences(t, hist.GetEvents(), map[string]bool{
		"workflow input":  true,
		"activity input":  true,
		"activity result": true,
		"workflow result": true,
	})
	for _, event := range hist.GetEvents() {
		if attrs := event.GetWorkflowExecutionStartedEventAttributes(); attrs != nil {
			pls := attrs.GetInput().GetPayloads()
			if len(pls) > 0 && strings.Contains(string(pls[0].GetData()), driverName) {
				foundDriver = true
			}
		}
	}
	assert.True(t, foundDriver, "downloaded history did not reference driver %q", driverName)
}

func assertHistoryReferences(t *testing.T, ctx context.Context, c client.Client, w client.WorkflowRun, want map[string]bool) {
	t.Helper()

	resp, err := c.WorkflowService().GetWorkflowExecutionHistory(ctx, &workflowservice.GetWorkflowExecutionHistoryRequest{
		Namespace: "default",
		Execution: &commonpb.WorkflowExecution{WorkflowId: w.GetID(), RunId: w.GetRunID()},
	})
	require.NoError(t, err)

	assertEventReferences(t, resp.GetHistory().GetEvents(), want)
}

func assertEventReferences(t *testing.T, events []*historypb.HistoryEvent, want map[string]bool) {
	t.Helper()

	references := map[string]bool{}
	for _, event := range events {
		switch {
		case event.GetWorkflowExecutionStartedEventAttributes() != nil:
			references["workflow input"] = isReference(event.GetWorkflowExecutionStartedEventAttributes().GetInput())
		case event.GetActivityTaskScheduledEventAttributes() != nil:
			references["activity input"] = isReference(event.GetActivityTaskScheduledEventAttributes().GetInput())
		case event.GetActivityTaskCompletedEventAttributes() != nil:
			references["activity result"] = isReference(event.GetActivityTaskCompletedEventAttributes().GetResult())
		case event.GetWorkflowExecutionCompletedEventAttributes() != nil:
			references["workflow result"] = isReference(event.GetWorkflowExecutionCompletedEventAttributes().GetResult())
		}
	}
	assert.Equal(t, want, references)
}

func isReference(payloads *commonpb.Payloads) bool {
	pls := payloads.GetPayloads()
	return len(pls) > 0 && string(pls[0].GetMetadata()["messageType"]) == externalStorageReferenceType
}

type memoryS3Server struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
}

func newMemoryS3Server(t *testing.T) *memoryS3Server {
	t.Helper()

	s := &memoryS3Server{
		objects: make(map[string][]byte),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("HEAD /{bucket}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		_, ok := s.objects[r.PathValue("bucket")+"/"+r.PathValue("key")]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("PUT /{bucket}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Lock()
		s.objects[r.PathValue("bucket")+"/"+r.PathValue("key")] = body
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /{bucket}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		body, ok := s.objects[r.PathValue("bucket")+"/"+r.PathValue("key")]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(body)
	})

	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *memoryS3Server) objectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objects)
}

func externalStorage(t *testing.T, endpoint string) converter.ExternalStorage {
	t.Helper()

	s3Client := s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: new(endpoint),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	})

	driver, err := s3driver.NewDriver(s3driver.Options{
		Client: awssdkv2.NewClient(s3Client),
		Bucket: s3driver.StaticBucket("payloads"),
	})
	require.NoError(t, err)

	return converter.ExternalStorage{
		Drivers:              []converter.StorageDriver{driver},
		PayloadSizeThreshold: 1024,
	}
}
