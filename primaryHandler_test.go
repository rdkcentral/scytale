// SPDX-FileCopyrightText: 2025 Comcast Cable Communications Management, LLC
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rdkcentral/webpa-common/v2/device"
	"github.com/rdkcentral/webpa-common/v2/service/monitor"
	"github.com/rdkcentral/webpa-common/v2/service/multiaccessor"
	"github.com/rdkcentral/webpa-common/v2/xhttp/fanout"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fanoutTargets returns the talaria url chosen for each device when the given endpoints
// are built with the options and fed the same set of instances.
func fanoutTargets(t *testing.T, devices []string, instances []string, opts ...fanout.ServiceEndpointsOption) []string {
	t.Helper()

	opts = append(opts, fanout.WithKeyFunc(func(r *http.Request) ([]byte, error) {
		id, err := device.ParseID(r.Header.Get(device.DeviceNameHeader))
		if err != nil {
			return nil, err
		}

		return id.Bytes(), nil
	}))

	endpoints := fanout.NewServiceEndpoints(opts...)
	endpoints.MonitorEvent(monitor.Event{Key: "talaria", Instances: instances})

	targets := make([]string, 0, len(devices))
	for _, d := range devices {
		r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/device", nil)
		r.Header.Set(device.DeviceNameHeader, d)

		urls, err := endpoints.FanoutURLs(r)
		require.NoError(t, err)
		require.Len(t, urls, 1)
		targets = append(targets, urls[0].String())
	}

	return targets
}

// TestFanoutHasherDefaults compares how talaria is chosen for a device by the hasher
// configured in v0.13.x (multiaccessor.NewMultiAccessorFactory built from the service
// config) with the library default scytale uses now.
func TestFanoutHasherDefaults(t *testing.T) {
	instances := make([]string, 0, 6)
	for i := 1; i <= 6; i++ {
		instances = append(instances, fmt.Sprintf("http://talaria-%d.example.com:6200", i))
	}

	devices := make([]string, 0, 500)
	for i := 0; i < 500; i++ {
		devices = append(devices, fmt.Sprintf("mac:%012x/aker/schedule", 0x087e64fde6af+i*7919))
	}

	current := fanoutTargets(t, devices, instances)

	tests := []struct {
		name       string
		builder    multiaccessor.Builder
		vnodeCount int
		// sameRouting is whether the configured factory is expected to pick the same
		// talaria as the default for every device
		sameRouting bool
	}{
		{
			name: "documented defaults, as in scytale.yaml",
			builder: multiaccessor.Builder{MultiAccessor: []multiaccessor.HasherConfig{
				{Type: multiaccessor.HostnameType},
			}},
			vnodeCount:  multiaccessor.DefaultVnodeCount,
			sameRouting: true,
		},
		{
			name:        "empty hasher config",
			vnodeCount:  multiaccessor.DefaultVnodeCount,
			sameRouting: true,
		},
		{
			name: "non default vnode count",
			builder: multiaccessor.Builder{MultiAccessor: []multiaccessor.HasherConfig{
				{Type: multiaccessor.HostnameType},
			}},
			vnodeCount: 7,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configured := fanoutTargets(t, devices, instances,
				fanout.WithHasherFactory(multiaccessor.NewMultiAccessorFactory(tc.builder, tc.vnodeCount)))

			if tc.sameRouting {
				assert.Equal(t, configured, current)
				return
			}

			// a differing config is no longer honored: log how many devices would be
			// sent to a different talaria than the old build chose
			var moved int
			for i := range configured {
				if configured[i] != current[i] {
					moved++
				}
			}

			t.Logf("%d of %d devices route to a different talaria than with the library default", moved, len(devices))
		})
	}
}
