// SPDX-FileCopyrightText: 2019 Comcast Cable Communications Management, LLC
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rdkcentral/wrp-go/v3"
	"github.com/rdkcentral/wrp-go/v3/wrphttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestNewFanoutHandler(t *testing.T) {
	assert := assert.New(t)

	assert.Panics(func() {
		newWRPFanoutHandler(nil)
	})

	assert.NotPanics(func() {
		assert.NotNil(newWRPFanoutHandler(http.NotFoundHandler()))
	})
}

func TestNewWRPFanoutHandlerWithPIDCheck(t *testing.T) {
	assert := assert.New(t)

	assert.Panics(func() {
		newWRPFanoutHandlerWithPIDCheck(http.NotFoundHandler(), nil)
	})

	assert.Panics(func() {
		newWRPFanoutHandlerWithPIDCheck(nil, &wrpPartnersAccess{})
	})
}

func TestFanoutRequest(t *testing.T) {
	testCases := []struct {
		Name         string
		Recorder     *httptest.ResponseRecorder
		Entity       *wrphttp.Entity
		Err          error
		ExpectedCode int
		Modify       bool
	}{
		{
			Name:         "wrp check errors",
			Recorder:     httptest.NewRecorder(),
			Entity:       new(wrphttp.Entity),
			Err:          ErrTokenMissing,
			ExpectedCode: 500,
		},
		{
			Name:     "wrp gets modified - happy path",
			Modify:   true,
			Recorder: httptest.NewRecorder(),
			Entity: &wrphttp.Entity{
				Format: wrp.Msgpack,
				Message: wrp.Message{
					Destination: "mac:1122334455/service",
				},
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.Name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			mockWRPAccessAuthority := new(mockWRPAccessAuthority)
			wrpFanoutHandler := newWRPFanoutHandlerWithPIDCheck(
				http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}), mockWRPAccessAuthority)

			wrpResponseWriter := newTestWRPResponseWriter(testCase.Recorder)

			r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost", nil)

			wrpRequest := &wrphttp.Request{
				Original: r,
				Entity:   testCase.Entity,
			}

			testEntity := testCase.Entity.Message
			mockWRPAccessAuthority.On("authorizeWRP", r.Context(), &testEntity).Return(testCase.Modify, testCase.Err)

			wrpFanoutHandler.ServeWRP(wrpResponseWriter, wrpRequest)

			if testCase.Err != nil {
				assert.Equal(testCase.ExpectedCode, testCase.Recorder.Code)
			} else {
				outgoingBody, err := io.ReadAll(r.Body)
				require.NoError(err)
				assert.Equal(int64(len(outgoingBody)), r.ContentLength)
				assert.Equal(testCase.Entity.Format.ContentType(), r.Header.Get("Content-Type"))
				assert.Equal(testCase.Entity.Message.Destination, r.Header.Get("X-Webpa-Device-Name"))
			}
		})
	}
}

// TestRawMsgpackPayloadIsForwarded proves that a request carrying X-Xmidt-* headers and
// a raw msgpack body (which is not a WRP envelope) is not dropped: the body becomes the
// payload of the WRP message that is sent to talaria.
func TestRawMsgpackPayloadIsForwarded(t *testing.T) {
	// msgpack for {"weekly": []}, deliberately not a valid WRP message
	rawPayload := append([]byte{0x81, 0xa6}, append([]byte("weekly"), 0x90)...)

	tests := []struct {
		name string
		wrap func(http.Handler) wrphttp.HandlerFunc
	}{
		{
			name: "no wrp check",
			wrap: newWRPFanoutHandler,
		},
		{
			name: "wrp check",
			wrap: func(h http.Handler) wrphttp.HandlerFunc {
				authority := new(mockWRPAccessAuthority)
				authority.On("authorizeWRP", mock.Anything, mock.Anything).Return(false, nil)
				return newWRPFanoutHandlerWithPIDCheck(h, authority)
			},
		},
	}

	incomingTypes := []string{wrp.Msgpack.ContentType(), wrp.MimeTypeOctetStream}

	for _, tc := range tests {
		for _, incomingType := range incomingTypes {
			t.Run(tc.name+"/"+incomingType, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)

				var (
					called      bool
					body        []byte
					contentType string
					length      int64
					deviceName  string
				)

				fanoutHandler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					called = true
					var err error
					body, err = io.ReadAll(r.Body)
					require.NoError(err)
					contentType = r.Header.Get("Content-Type")
					length = r.ContentLength
					deviceName = r.Header.Get("X-Webpa-Device-Name")
				})

				handler := wrphttp.NewHTTPHandler(tc.wrap(fanoutHandler),
					wrphttp.WithDecoder(wrphttp.DecodeEntityFromSources(wrp.Msgpack, true)),
					wrphttp.WithNewResponseWriter(nonWRPResponseWriterFactory))

				r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/device", bytes.NewReader(rawPayload))
				r.Header.Set("Content-Type", incomingType)
				r.Header.Set(wrphttp.MessageTypeHeader, "Update")
				r.Header.Set("X-Webpa-Device-Name", "mac:087e64fde6af/aker/schedule")
				r.Header.Set("X-Xmidt-Source", "dns:ramki")
				r.Header.Set("X-Xmidt-Transaction-Uuid", "514cfdb9-9f4b-4239-99be-73e3b1afb9de")

				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)

				require.True(called, "fanout handler was not reached, response code %d", w.Code)
				assert.Equal(wrp.Msgpack.ContentType(), contentType)
				assert.Equal(int64(len(body)), length)
				assert.NotEmpty(body)

				var msg wrp.Message
				require.NoError(wrp.NewDecoderBytes(body, wrp.Msgpack).Decode(&msg))
				assert.Equal(wrp.UpdateMessageType, msg.Type)
				assert.Equal(rawPayload, msg.Payload)
				// the incoming content type only labels the payload inside the envelope
				assert.Equal(incomingType, msg.ContentType)
				assert.Equal(msg.Destination, deviceName)
			})
		}
	}
}

func TestNonWRPResponseWriterFactory(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	w, err := nonWRPResponseWriterFactory(nil, nil)
	require.NoError(err)
	require.NotNil(t, w)
	a, err := w.WriteWRP(nil)
	require.NoError(err)
	assert.Zero(a)
	b, err := w.WriteWRPBytes(wrp.Msgpack, nil)
	require.NoError(err)
	assert.Zero(b)
	c := w.WRPFormat()
	assert.Equal(wrp.Msgpack, c)
}
