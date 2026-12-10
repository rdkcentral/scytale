// SPDX-FileCopyrightText: 2026 Comcast Cable Communications Management, LLC
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/rdkcentral/candlelight"
	"github.com/rdkcentral/wrp-go/v3"
	"github.com/rdkcentral/wrp-go/v3/wrphttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// receivedRequest is what the fake talaria saw.
type receivedRequest struct {
	method string
	path   string
	header http.Header
	body   []byte
}

// fakeTalaria records the requests scytale fans out to it.
type fakeTalaria struct {
	*httptest.Server

	mu       sync.Mutex
	requests []receivedRequest
}

func newFakeTalaria(t *testing.T) *fakeTalaria {
	t.Helper()

	f := new(fakeTalaria)
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)

		f.mu.Lock()
		f.requests = append(f.requests, receivedRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: body})
		f.mu.Unlock()

		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(f.Close)

	return f
}

func (f *fakeTalaria) received() []receivedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]receivedRequest(nil), f.requests...)
}

// newIntegrationHandler builds the real primary handler, router, tracing and auth chain
// included, with basic auth and a single fixed fanout endpoint.
func newIntegrationHandler(t *testing.T, talariaURL string) http.Handler {
	t.Helper()

	registry, _ := newAuthChainMetrics(t)
	tracing, err := candlelight.New(candlelight.Config{
		ApplicationName: "scytale",
		Provider:        "stdout",
		SkipTraceExport: true,
		ParentBased:     "honor",
		NoParent:        "always",
	})
	require.NoError(t, err)

	config := basicConfig("user:pass") + `
fanout:
  endpoints: ["` + talariaURL + `"]
  pathPrefix: "/api/v3"
`

	handler, err := NewPrimaryHandler(zap.NewNop(), newAuthChainViper(t, config), registry, nil, tracing)
	require.NoError(t, err)

	return handler
}

// TestPrimaryHandlerForwardsRawPayload sends the same kind of request as the aker schedule
// update through the whole handler (candlelight tracing, router, auth, WRP decoding and
// fanout) and checks that talaria receives the raw payload intact, whatever the request's
// Content-Type is.
func TestPrimaryHandlerForwardsRawPayload(t *testing.T) {
	// msgpack for {"weekly": []}, deliberately not a valid WRP message
	rawPayload := append([]byte{0x81, 0xa6}, append([]byte("weekly"), 0x90)...)

	const (
		traceID     = "4bf92f3577b34da6a3ce929d0e0e4736"
		traceparent = "00-" + traceID + "-00f067aa0ba902b7-01"
	)

	for _, contentType := range []string{wrp.Msgpack.ContentType(), wrp.MimeTypeOctetStream} {
		t.Run(contentType, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			talaria := newFakeTalaria(t)
			handler := newIntegrationHandler(t, talaria.URL)

			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v3/device", bytes.NewReader(rawPayload))
			r.Header.Set("Authorization", basicAuthorization("user", "pass"))
			r.Header.Set("Content-Type", contentType)
			r.Header.Set(wrphttp.MessageTypeHeader, "Update")
			r.Header.Set("X-Webpa-Device-Name", "mac:087e64fde6af/aker/schedule")
			r.Header.Set("X-Xmidt-Source", "dns:ramki")
			r.Header.Set("X-Xmidt-Transaction-Uuid", "514cfdb9-9f4b-4239-99be-73e3b1afb9de")
			r.Header.Set("Traceparent", traceparent)

			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			require.Equal(http.StatusOK, w.Code, "response body: %q", w.Body.String())

			got := talaria.received()
			require.Len(got, 1)

			assert.Equal(http.MethodPost, got[0].method)
			assert.Equal("/api/v3/device/send", got[0].path)
			assert.Equal(wrp.Msgpack.ContentType(), got[0].header.Get("Content-Type"))
			assert.Contains(got[0].header.Get("Traceparent"), traceID)

			var msg wrp.Message
			require.NoError(wrp.NewDecoderBytes(got[0].body, wrp.Msgpack).Decode(&msg), "body: %q", string(got[0].body))
			assert.Equal(wrp.UpdateMessageType, msg.Type)
			assert.Equal(rawPayload, msg.Payload, "talaria must receive the raw payload")
			assert.True(strings.HasPrefix(msg.Destination, "mac:087e64fde6af"), "destination: %s", msg.Destination)
		})
	}
}
