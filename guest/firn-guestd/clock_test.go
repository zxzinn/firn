package main

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

func TestClockTarget(t *testing.T) {
	host := time.UnixMilli(1797682527000)
	for _, tc := range []struct {
		name          string
		skew, latency time.Duration
		adjust        bool
	}{
		{"sleep", -24087 * time.Second, time.Millisecond, true},
		{"ahead", time.Minute, time.Millisecond, true},
		{"jitter", time.Second, time.Millisecond, false},
		{"late", -time.Hour, 2 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := host.Add(tc.skew)
			sample := binary.BigEndian.AppendUint64(nil, uint64(host.UnixMilli()))
			got, err := clockTarget(bytes.NewReader(sample), now.Add(-tc.latency), func() time.Time { return now })
			if err != nil || (tc.adjust && !got.Equal(host)) || (!tc.adjust && !got.IsZero()) {
				t.Fatalf("target %v, error %v", got, err)
			}
		})
	}
	for _, invalid := range [][]byte{{1}, make([]byte, 8)} {
		if _, err := clockTarget(bytes.NewReader(invalid), time.Now(), time.Now); err == nil {
			t.Fatal("accepted invalid sample")
		}
	}
}
