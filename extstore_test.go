package rrtemporal

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/roadrunner-temporal/v6/api"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
)

func TestConfigInitDefault_ExternalStorage(t *testing.T) {
	cases := []struct {
		name    string
		storage *ExternalStorage
		err     string
	}{
		{
			name:    "negative threshold",
			storage: &ExternalStorage{PayloadSizeThreshold: -1, S3: &S3Storage{Bucket: "payloads"}},
			err:     "external_storage.payload_size_threshold must not be negative",
		},
		{
			name:    "s3 without section",
			storage: &ExternalStorage{},
			err:     "external_storage.s3.bucket must be set for the s3 driver",
		},
		{
			name:    "s3 without bucket",
			storage: &ExternalStorage{S3: &S3Storage{Region: "us-east-1"}},
			err:     "external_storage.s3.bucket must be set for the s3 driver",
		},
		{
			name:    "s3 section with another driver",
			storage: &ExternalStorage{Driver: "custom", S3: &S3Storage{Bucket: "payloads"}},
			err:     `external_storage.s3 is set, but the driver is "custom"`,
		},
		{
			name:    "endpoint without scheme",
			storage: &ExternalStorage{S3: &S3Storage{Bucket: "payloads", Endpoint: "minio:9000"}},
			err:     `external_storage.s3.endpoint must be an absolute http or https URL, got "minio:9000"`,
		},
		{
			name:    "endpoint with non-http scheme",
			storage: &ExternalStorage{S3: &S3Storage{Bucket: "payloads", Endpoint: "ftp://minio:9000"}},
			err:     `external_storage.s3.endpoint must be an absolute http or https URL, got "ftp://minio:9000"`,
		},
		{
			name:    "endpoint without host",
			storage: &ExternalStorage{S3: &S3Storage{Bucket: "payloads", Endpoint: "http://"}},
			err:     `external_storage.s3.endpoint must be an absolute http or https URL, got "http://"`,
		},
		{
			name:    "key without secret",
			storage: &ExternalStorage{S3: &S3Storage{Bucket: "payloads", Key: "key"}},
			err:     "external_storage.s3.key and external_storage.s3.secret must be set together",
		},
		{
			name:    "secret without key",
			storage: &ExternalStorage{S3: &S3Storage{Bucket: "payloads", Secret: "secret"}},
			err:     "external_storage.s3.key and external_storage.s3.secret must be set together",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := (&Config{ExternalStorage: tc.storage}).InitDefault()

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.err)
		})
	}
}

func TestConfigInitDefault_ExternalStorageValid(t *testing.T) {
	cases := []struct {
		name           string
		storage        *ExternalStorage
		expectedDriver string
	}{
		{
			name:           "defaults to s3",
			storage:        &ExternalStorage{S3: &S3Storage{Bucket: "payloads", Endpoint: "http://127.0.0.1:9000"}},
			expectedDriver: "s3",
		},
		{
			name:           "registered custom driver",
			storage:        &ExternalStorage{Driver: "custom"},
			expectedDriver: "custom",
		},
		{
			name:           "s3 with credentials and https endpoint",
			storage:        &ExternalStorage{Driver: "s3", S3: &S3Storage{Bucket: "payloads", Endpoint: "https://s3.example.com", Key: "key", Secret: "secret"}},
			expectedDriver: "s3",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{ExternalStorage: tc.storage}

			require.NoError(t, cfg.InitDefault())
			assert.Equal(t, tc.expectedDriver, cfg.ExternalStorage.Driver)
		})
	}
}

func TestNewS3StorageDriver_RequiresRegion(t *testing.T) {
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_DEFAULTS_MODE", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing"))

	_, err := newS3StorageDriver(&S3Storage{Bucket: "payloads"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "external_storage.s3.region is not set")
}

type stubStorageDriver struct {
	name string
}

func (s stubStorageDriver) Name() string { return s.name }

func (stubStorageDriver) Type() string { return "stub" }

func (stubStorageDriver) Store(converter.StorageDriverStoreContext, []*commonpb.Payload) ([]converter.StorageDriverClaim, error) {
	return nil, nil
}

func (stubStorageDriver) Retrieve(converter.StorageDriverRetrieveContext, []converter.StorageDriverClaim) ([]*commonpb.Payload, error) {
	return nil, nil
}

type testStorageDriver struct {
	pluginName string
	driver     converter.StorageDriver
}

func (d testStorageDriver) Name() string {
	if d.pluginName != "" {
		return d.pluginName
	}
	return "custom"
}

func (d testStorageDriver) StorageDriver() converter.StorageDriver { return d.driver }

func TestInitExternalStorage_BuiltInS3(t *testing.T) {
	p := testPluginWithStorage(&ExternalStorage{
		Driver:               "s3",
		PayloadSizeThreshold: 2048,
		S3: &S3Storage{
			Bucket:     "payloads",
			Region:     "us-east-1",
			DriverName: "custom-s3",
		},
	})

	require.NoError(t, p.initExternalStorage())
	require.Len(t, p.temporal.externalStorage.Drivers, 1)
	require.NotNil(t, p.temporal.externalStorage.Drivers[0])
	assert.Equal(t, "custom-s3", p.temporal.externalStorage.Drivers[0].Name())
	assert.Equal(t, 2048, p.temporal.externalStorage.PayloadSizeThreshold)
}

func TestInitExternalStorage_UsesRegisteredDriver(t *testing.T) {
	driver := stubStorageDriver{name: "registered"}
	p := testPluginWithStorage(&ExternalStorage{Driver: "custom", PayloadSizeThreshold: 1024})
	p.temporal.storageDrivers["custom"] = testStorageDriver{driver: driver}

	require.NoError(t, p.initExternalStorage())
	require.Equal(t, []converter.StorageDriver{driver}, p.temporal.externalStorage.Drivers)
	assert.Equal(t, 1024, p.temporal.externalStorage.PayloadSizeThreshold)
}

func TestInitExternalStorage_Errors(t *testing.T) {
	cases := []struct {
		name    string
		storage *ExternalStorage
		drivers map[string]api.StorageDriver
		err     string
	}{
		{
			name:    "unknown driver",
			storage: &ExternalStorage{Driver: "missing"},
			err:     `external storage driver "missing" is not registered`,
		},
		{
			name:    "nil driver",
			storage: &ExternalStorage{Driver: "custom"},
			drivers: map[string]api.StorageDriver{"custom": testStorageDriver{driver: nil}},
			err:     `external storage driver "custom" returned a nil driver`,
		},
		{
			name:    "empty driver name",
			storage: &ExternalStorage{Driver: "custom"},
			drivers: map[string]api.StorageDriver{"custom": testStorageDriver{driver: stubStorageDriver{name: ""}}},
			err:     `external storage driver "custom" has an empty name`,
		},
		{
			name:    "s3 missing region",
			storage: &ExternalStorage{Driver: "s3", S3: &S3Storage{Bucket: "payloads"}},
			err:     "external_storage.s3.region is not set",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AWS_REGION", "")
			t.Setenv("AWS_DEFAULT_REGION", "")
			t.Setenv("AWS_DEFAULTS_MODE", "")
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing"))
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing"))

			p := testPluginWithStorage(tc.storage)
			maps.Copy(p.temporal.storageDrivers, tc.drivers)

			err := p.initExternalStorage()

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.err)
		})
	}
}

func TestInitExternalStorage_DisabledWithoutConfig(t *testing.T) {
	p := testPluginWithStorage(nil)

	require.NoError(t, p.initExternalStorage())
	assert.Empty(t, p.temporal.externalStorage.Drivers)
}

func TestPluginCollects_StorageDriver(t *testing.T) {
	var logs bytes.Buffer
	p := &Plugin{
		log:      slog.New(slog.NewTextHandler(&logs, nil)),
		temporal: &temporal{storageDrivers: make(map[string]api.StorageDriver)},
	}

	collectors := p.Collects()
	require.Len(t, collectors, 3)

	first := testStorageDriver{pluginName: "custom", driver: stubStorageDriver{name: "first"}}
	second := testStorageDriver{pluginName: "custom", driver: stubStorageDriver{name: "second"}}

	collectors[2].Callback(first)
	assert.Equal(t, first, p.temporal.storageDrivers["custom"])
	assert.Empty(t, logs.String())

	collectors[2].Callback(second)
	assert.Equal(t, second, p.temporal.storageDrivers["custom"])
	assert.Contains(t, logs.String(), "storage driver with this name is already registered, overwriting")
}

func TestNewS3StorageDriver_UsesLimiterAndNamespace(t *testing.T) {
	srv := newMemoryS3Server(t)

	driver, err := newS3StorageDriver(&S3Storage{
		Bucket:         "payloads",
		Region:         "us-east-1",
		Endpoint:       srv.URL,
		ForcePathStyle: true,
		Key:            "test",
		Secret:         "test",
	})
	require.NoError(t, err)

	storeLimiter := &recordingLimiter[*commonpb.Payload]{}
	input := &commonpb.Payload{
		Metadata: map[string][]byte{"encoding": []byte("json/plain")},
		Data:     []byte(`"hello"`),
	}

	claims, err := driver.Store(converter.StorageDriverStoreContext{
		Context:   t.Context(),
		Namespace: "custom-ns",
		Limiter:   storeLimiter,
	}, []*commonpb.Payload{input})
	require.NoError(t, err)
	require.Len(t, claims, 1)
	assert.Equal(t, int64(1), storeLimiter.calls.Load())
	assert.True(t, strings.HasPrefix(claims[0].ClaimData["key"], "v0/ns/custom-ns/d/sha256/"), "got key %q", claims[0].ClaimData["key"])

	retrieveLimiter := &recordingLimiter[converter.StorageDriverClaim]{}
	out, err := driver.Retrieve(converter.StorageDriverRetrieveContext{
		Context: t.Context(),
		Limiter: retrieveLimiter,
	}, claims)
	require.NoError(t, err)
	require.Len(t, out, 1)
	assert.Equal(t, int64(1), retrieveLimiter.calls.Load())
	assert.Equal(t, input.GetData(), out[0].GetData())
}

func TestNewS3StorageDriver_EndpointDoesNotOverrideSTS(t *testing.T) {
	s3Srv := newMemoryS3Server(t)

	var stsCalls atomic.Int64
	stsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stsCalls.Add(1)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleWithWebIdentityResult>
    <Credentials>
      <AccessKeyId>AKIAIOSFODNN7EXAMPLE</AccessKeyId>
      <SecretAccessKey>wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY</SecretAccessKey>
      <SessionToken>session-token</SessionToken>
      <Expiration>2099-01-01T00:00:00Z</Expiration>
    </Credentials>
  </AssumeRoleWithWebIdentityResult>
</AssumeRoleWithWebIdentityResponse>`)
	}))
	t.Cleanup(stsSrv.Close)

	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("dummy-jwt-token"), 0o600))

	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing-creds"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_DEFAULTS_MODE", "")
	t.Setenv("AWS_ENDPOINT_URL", "")
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::123456789012:role/test")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokenPath)
	t.Setenv("AWS_ENDPOINT_URL_STS", stsSrv.URL)

	driver, err := newS3StorageDriver(&S3Storage{
		Bucket:         "payloads",
		Region:         "us-east-1",
		Endpoint:       s3Srv.URL,
		ForcePathStyle: true,
	})
	require.NoError(t, err)

	input := &commonpb.Payload{
		Metadata: map[string][]byte{"encoding": []byte("json/plain")},
		Data:     []byte(`"sts-scoped"`),
	}

	claims, err := driver.Store(converter.StorageDriverStoreContext{
		Context:   t.Context(),
		Namespace: "default",
	}, []*commonpb.Payload{input})
	require.NoError(t, err)
	require.Len(t, claims, 1)
	assert.Equal(t, int64(1), stsCalls.Load())
}

type recordingLimiter[T any] struct {
	calls atomic.Int64
}

func (l *recordingLimiter[T]) Permit(_ context.Context, _ T, fn func() error) error {
	l.calls.Add(1)
	return fn()
}

func newMemoryS3Server(t *testing.T) *httptest.Server {
	t.Helper()

	var mu sync.Mutex
	objects := make(map[string][]byte)

	mux := http.NewServeMux()
	mux.HandleFunc("HEAD /{bucket}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		_, ok := objects[r.PathValue("bucket")+"/"+r.PathValue("key")]
		mu.Unlock()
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
		mu.Lock()
		objects[r.PathValue("bucket")+"/"+r.PathValue("key")] = body
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /{bucket}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body, ok := objects[r.PathValue("bucket")+"/"+r.PathValue("key")]
		mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(body)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func testPluginWithStorage(storage *ExternalStorage) *Plugin {
	return &Plugin{
		config:   &Config{ExternalStorage: storage},
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		temporal: &temporal{storageDrivers: make(map[string]api.StorageDriver)},
	}
}
