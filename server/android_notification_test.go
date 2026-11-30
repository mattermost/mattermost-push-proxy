// Copyright (c) 2015 Mattermost, Inc. All Rights Reserved.
// See License.txt for license information.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/messaging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"

	"github.com/mattermost/mattermost/server/public/shared/mlog"
)

func TestAndroidInitialize(t *testing.T) {
	fileName := FindConfigFile("mattermost-push-proxy.sample.json")
	cfg, err := LoadConfig(fileName)
	require.NoError(t, err)

	logger, err := mlog.NewLogger()
	require.NoError(t, err)

	// Verify error for no service file
	pushSettings := AndroidPushSettings{}
	cfg.AndroidPushSettings[0] = pushSettings
	require.Error(t, NewAndroidNotificationServer(cfg.AndroidPushSettings[0], logger, nil, nil, cfg.SendTimeoutSec, cfg.RetryTimeoutSec).Initialize())

	f, err := os.CreateTemp("", "example")
	require.NoError(t, err)
	defer os.Remove(f.Name()) // clean up

	cfg.AndroidPushSettings[0].ServiceFileLocation = f.Name()

	// Verify error for bad JSON
	_, err = f.Write([]byte("badJSON"))
	require.NoError(t, err)
	require.Error(t, NewAndroidNotificationServer(cfg.AndroidPushSettings[0], logger, nil, nil, cfg.SendTimeoutSec, cfg.RetryTimeoutSec).Initialize())

	require.NoError(t, f.Truncate(0))
	_, err = f.Seek(0, 0)
	require.NoError(t, err)

	// Verify no error for dummy JSON
	require.NoError(t, json.NewEncoder(f).Encode(serviceAccount{
		Type:      "service_account",
		ProjectID: "sample",
	}))
	require.NoError(t, f.Sync())
	require.NoError(t, NewAndroidNotificationServer(cfg.AndroidPushSettings[0], logger, nil, nil, cfg.SendTimeoutSec, cfg.RetryTimeoutSec).Initialize())

	require.NoError(t, f.Close())
}

// Copied from firebase.google.com/go/v4@v4.14.0/internal/errors.go
type ErrorCode string
type FirebaseError struct {
	ErrorCode ErrorCode
	String    string
	Response  *http.Response
	Ext       map[string]interface{}
}

func (fe *FirebaseError) Error() string {
	return fe.String
}

func TestAndroidCheckCredentialExpiry(t *testing.T) {
	t.Run("logs Error when credentials are rejected", func(t *testing.T) {
		logger, buf := newCapturingLogger(t)
		me := &AndroidNotificationServer{
			AndroidPushSettings: AndroidPushSettings{Type: "android"},
			logger:              logger,
			sendTimeout:         time.Second,
			validateToken: func(_ context.Context) error {
				return errors.New("service account key revoked")
			},
		}

		me.checkCredentialExpiry()

		records := flushLogs(t, logger, buf)
		require.Len(t, records, 1)
		assert.Equal(t, "error", records[0]["level"])
		assert.Contains(t, records[0]["msg"], "FCM credentials rejected")
		assert.Equal(t, "android", records[0]["target_type"])
	})

	t.Run("logs Warn on timeout", func(t *testing.T) {
		logger, buf := newCapturingLogger(t)
		me := &AndroidNotificationServer{
			AndroidPushSettings: AndroidPushSettings{Type: "android"},
			logger:              logger,
			sendTimeout:         time.Second,
			validateToken: func(_ context.Context) error {
				return context.DeadlineExceeded
			},
		}

		me.checkCredentialExpiry()

		records := flushLogs(t, logger, buf)
		require.Len(t, records, 1)
		assert.Equal(t, "warn", records[0]["level"])
		assert.Contains(t, records[0]["msg"], "timed out")
	})

	t.Run("validates with a bounded context and stays silent on success", func(t *testing.T) {
		logger, buf := newCapturingLogger(t)
		var hasDeadline bool
		me := &AndroidNotificationServer{
			AndroidPushSettings: AndroidPushSettings{Type: "android"},
			logger:              logger,
			sendTimeout:         time.Second,
			validateToken: func(ctx context.Context) error {
				_, hasDeadline = ctx.Deadline()
				return nil
			},
		}

		me.checkCredentialExpiry()

		assert.True(t, hasDeadline, "validation should be bounded by sendTimeout")
		assert.Empty(t, flushLogs(t, logger, buf), "successful validation should not log")
	})

	t.Run("no validator is a no-op", func(t *testing.T) {
		logger, buf := newCapturingLogger(t)
		me := &AndroidNotificationServer{
			AndroidPushSettings: AndroidPushSettings{Type: "android"},
			logger:              logger,
		}

		me.checkCredentialExpiry()

		assert.Nil(t, me.validateToken)
		assert.Empty(t, flushLogs(t, logger, buf))
	})
}

func TestGetErrorCode(t *testing.T) {
	var errorCode ErrorCode = "some error code"
	err := &FirebaseError{
		ErrorCode: errorCode,
	}

	extractedCode, found := getErrorCode(err)
	require.True(t, found)
	require.Equal(t, string(errorCode), extractedCode)

	extractedCode, found = getErrorCode(errors.New("non firebase error"))
	require.Equal(t, "", extractedCode)
	require.False(t, found)
}

// newTestFCMServer returns an AndroidNotificationServer whose FCM client talks
// to an httptest server that answers every send with the given status and
// body. calls is incremented once per HTTP request reaching the server.
func newTestFCMServer(t *testing.T, status int, body string, calls *atomic.Int32) *AndroidNotificationServer {
	t.Helper()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)

	app, err := firebase.NewApp(context.Background(), &firebase.Config{ProjectID: "test"},
		option.WithEndpoint(ts.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	client, err := app.Messaging(context.Background())
	require.NoError(t, err)

	logger, err := mlog.NewLogger()
	require.NoError(t, err)

	me := NewAndroidNotificationServer(AndroidPushSettings{Type: "android_rn"}, logger, nil, nil, 30, 10)
	me.client = client
	return me
}

func TestSendNotificationWithRetryQuotaExceeded(t *testing.T) {
	var calls atomic.Int32
	me := newTestFCMServer(t, http.StatusTooManyRequests,
		`{"error":{"code":429,"message":"Device quota exceeded.","status":"RESOURCE_EXHAUSTED","details":[`+
			`{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"QUOTA_EXCEEDED"}]}}`, &calls)

	start := time.Now()
	err := me.SendNotificationWithRetry(&messaging.Message{Token: "token"})

	require.Error(t, err)
	assert.True(t, messaging.IsQuotaExceeded(err))
	assert.EqualValues(t, 1, calls.Load(), "quota exceeded must not be retried")
	assert.Less(t, time.Since(start), 900*time.Millisecond, "must not wait for backoff")
}

func TestSendNotificationWithRetryInternalIsRetried(t *testing.T) {
	var calls atomic.Int32
	me := newTestFCMServer(t, http.StatusInternalServerError,
		`{"error":{"code":500,"message":"Internal error encountered.","status":"INTERNAL","details":[`+
			`{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"INTERNAL"}]}}`, &calls)

	err := me.SendNotificationWithRetry(&messaging.Message{Token: "token"})

	require.Error(t, err)
	assert.True(t, messaging.IsInternal(err))
	assert.EqualValues(t, MAX_RETRIES, calls.Load(), "internal errors keep being retried")
}

func TestAndroidFailureReason(t *testing.T) {
	quotaBody := func(msg string) string {
		return `{"error":{"code":429,"message":"` + msg + `","status":"RESOURCE_EXHAUSTED","details":[` +
			`{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"QUOTA_EXCEEDED"}]}}`
	}

	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"device quota", http.StatusTooManyRequests, quotaBody("Device quota exceeded."), deviceQuotaExceeded},
		{"device quota without period and different case", http.StatusTooManyRequests, quotaBody("device Quota exceeded"), deviceQuotaExceeded},
		{"project message rate keeps quota reason", http.StatusTooManyRequests, quotaBody("Message rate exceeded."), quotaExceeded},
		{"topic quota keeps quota reason", http.StatusTooManyRequests, quotaBody("Topic quota exceeded."), quotaExceeded},
		{"reworded device message keeps quota reason", http.StatusTooManyRequests, quotaBody("Too many messages to this device."), quotaExceeded},
		{
			"device text without quota error code is not device quota", http.StatusInternalServerError,
			`{"error":{"code":500,"message":"Device quota exceeded.","status":"INTERNAL","details":[` +
				`{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"INTERNAL"}]}}`,
			internalError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			me := newTestFCMServer(t, tc.status, tc.body, &calls)
			err := me.SendNotificationWithRetry(&messaging.Message{Token: "token"})
			require.Error(t, err)
			assert.Equal(t, tc.want, androidFailureReason(err))
		})
	}

	assert.Equal(t, "unknown transport error", androidFailureReason(errors.New("boom")))
}
