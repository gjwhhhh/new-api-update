package common

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBodyStoragePreservesUnknownLengthLimitFailureAcrossMiddleware(t *testing.T) {
	previousLimit := constant.MaxRequestBodyMB
	constant.MaxRequestBodyMB = 1
	t.Cleanup(func() { constant.MaxRequestBodyMB = previousLimit })
	body := strings.Repeat(" ", (1<<20)+1) + `{"input":"must not relay the remaining fragment"}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	c.Request.ContentLength = -1
	_, err := GetBodyStorage(c)
	require.ErrorIs(t, err, ErrRequestBodyTooLarge)
	storage, nextErr := GetBodyStorage(c)
	if storage != nil {
		t.Cleanup(func() { require.NoError(t, storage.Close()) })
	}
	require.ErrorIs(t, nextErr, ErrRequestBodyTooLarge, "the guard must see the same failure already observed by auditing")
	assert.Nil(t, storage)
}

func withDiskSpillConfig(t *testing.T) {
	t.Helper()
	previous := GetDiskCacheConfig()
	t.Cleanup(func() { SetDiskCacheConfig(previous) })
	SetDiskCacheConfig(DiskCacheConfig{
		Enabled:     false,
		ThresholdMB: 1,
		MaxSizeMB:   64,
		Path:        t.TempDir(),
	})
}

func TestCreateBodyStorageFromReaderSpillsToDiskWhenCacheDisabled(t *testing.T) {
	withDiskSpillConfig(t)
	payload := bytes.Repeat([]byte("a"), 2<<20)
	storage, err := CreateBodyStorageFromReader(bytes.NewReader(payload), int64(len(payload)), 128<<20)
	require.NoError(t, err)
	t.Cleanup(func() { _ = storage.Close() })
	assert.True(t, storage.IsDisk())
	got, err := io.ReadAll(storage)
	require.NoError(t, err)
	assert.Equal(t, payload, got)
}

func TestCreateBodyStorageFromReaderKeepsSmallBodiesInMemory(t *testing.T) {
	withDiskSpillConfig(t)
	payload := []byte(`{"input":"hello"}`)
	storage, err := CreateBodyStorageFromReader(bytes.NewReader(payload), int64(len(payload)), 128<<20)
	require.NoError(t, err)
	t.Cleanup(func() { _ = storage.Close() })
	assert.False(t, storage.IsDisk())
	got, err := io.ReadAll(storage)
	require.NoError(t, err)
	assert.Equal(t, payload, got)
}

func TestCreateBodyStorageFromReaderSpillsUnknownLengthAfterThreshold(t *testing.T) {
	withDiskSpillConfig(t)
	payload := bytes.Repeat([]byte("b"), 2<<20)
	storage, err := CreateBodyStorageFromReader(bytes.NewReader(payload), -1, 128<<20)
	require.NoError(t, err)
	t.Cleanup(func() { _ = storage.Close() })
	assert.True(t, storage.IsDisk())
	got, err := io.ReadAll(storage)
	require.NoError(t, err)
	assert.Equal(t, payload, got)
}

func TestUnmarshalBodyReusableStreamDecodesDiskJSON(t *testing.T) {
	withDiskSpillConfig(t)
	gin.SetMode(gin.TestMode)
	payload := []byte(`{"model":"gpt-test","input":"` + strings.Repeat("x", 2<<20) + `"}`)
	storage, err := CreateBodyStorageFromReader(bytes.NewReader(payload), int64(len(payload)), 128<<20)
	require.NoError(t, err)
	require.True(t, storage.IsDisk())
	t.Cleanup(func() { _ = storage.Close() })

	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", http.NoBody)
	context.Request.Header.Set("Content-Type", "application/json")
	context.Set(KeyBodyStorage, storage)

	var decoded struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}
	require.NoError(t, UnmarshalBodyReusable(context, &decoded))
	assert.Equal(t, "gpt-test", decoded.Model)
	assert.Equal(t, strings.Repeat("x", 2<<20), decoded.Input)
}

func TestPeekBodyStorageDoesNotReadRequestBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("secret"))
	storage, ok := PeekBodyStorage(context)
	assert.False(t, ok)
	assert.Nil(t, storage)
}

func TestNewReplayableBodyReaderKeepsStorageLifecycleWithCaller(t *testing.T) {
	payload := []byte(`{"model":"test-model","input":"hello"}`)
	storage, err := CreateBodyStorage(payload)
	require.NoError(t, err)
	defer storage.Close()

	body := NewReplayableBodyReader(storage)
	assert.EqualValues(t, len(payload), body.Size())
	_, exposesCloser := any(body).(io.Closer)
	assert.False(t, exposesCloser, "the request body must not expose the storage closer")

	req, err := http.NewRequest(http.MethodPost, "https://example.com", body)
	require.NoError(t, err)
	require.NoError(t, req.Body.Close())

	replayBody, err := body.NewReader()
	require.NoError(t, err, "closing the HTTP request body must not close the storage")
	replay, err := io.ReadAll(replayBody)
	require.NoError(t, err)
	require.NoError(t, replayBody.Close())
	assert.Equal(t, payload, replay)

	require.NoError(t, storage.Close())
	_, err = body.NewReader()
	require.ErrorIs(t, err, ErrStorageClosed)
}
