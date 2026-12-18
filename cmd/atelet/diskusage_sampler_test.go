// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"go.ate.dev/substrate/internal/ateattr"
)

// runSampler starts d.run and returns a stop function that waits for it to end.
func runSampler(d *diskUsage) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		d.run(ctx)
		close(done)
	}()
	return func() {
		cancel()
		<-done
	}
}

func TestDiskUsageRunSamplesEveryPeriod(t *testing.T) {
	useTempNodeDirs(t)
	calls := make(chan struct{}, 64)
	d, reader := newTestDiskUsage(t, func() (int64, error) {
		calls <- struct{}{}
		return 7, nil
	})
	d.period = time.Millisecond
	stop := runSampler(d)
	for range 3 {
		<-calls
	}
	stop()
	if got := diskPoints(t, reader)[ateattr.DiskClassImageCache]; got != 7 {
		t.Fatalf("image_cache %d, want 7", got)
	}
}

func TestDiskUsageRunSamplesAtStart(t *testing.T) {
	useTempNodeDirs(t)
	calls := make(chan struct{}, 64)
	d, _ := newTestDiskUsage(t, func() (int64, error) {
		calls <- struct{}{}
		return 7, nil
	})
	d.period = time.Hour
	stop := runSampler(d)
	<-calls
	stop()
	if len(calls) != 0 {
		t.Fatalf("%d extra samples before the first tick", len(calls))
	}
}

// failMeter fails the callback registration, and the gauge when failGauge is set.
type failMeter struct {
	metric.Meter
	failGauge bool
}

func (m failMeter) Int64ObservableGauge(name string, opts ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	if m.failGauge {
		return nil, errors.New("gauge failed")
	}
	return m.Meter.Int64ObservableGauge(name, opts...)
}

func (m failMeter) RegisterCallback(metric.Callback, ...metric.Observable) (metric.Registration, error) {
	return nil, errors.New("callback failed")
}

func TestNewDiskUsageErrors(t *testing.T) {
	meter := sdkmetric.NewMeterProvider().Meter("atelet")
	tests := []struct {
		name string
		m    failMeter
	}{
		{"gauge", failMeter{Meter: meter, failGauge: true}},
		{"callback", failMeter{Meter: meter}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newDiskUsage(tc.m, nil)
			if err == nil || !strings.Contains(err.Error(), tc.name+" failed") {
				t.Fatalf("got %v, want the %s error", err, tc.name)
			}
		})
	}
}
