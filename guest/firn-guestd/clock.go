package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"time"
)

// Use a fresh host sample after sleep. Ignore ordinary jitter and slow replies.
func clockTarget(r io.Reader, started time.Time, now func() time.Time) (time.Time, error) {
	var millis int64
	if err := binary.Read(r, binary.BigEndian, &millis); err != nil {
		return time.Time{}, err
	}
	end := now()
	if end.Sub(started) > time.Second {
		return time.Time{}, nil
	}
	if millis < 1577836800000 || millis >= 4102444800000 {
		return time.Time{}, fmt.Errorf("invalid host epoch %d", millis)
	}
	host := time.UnixMilli(millis)
	if host.Sub(end).Abs() < 2*time.Second {
		return time.Time{}, nil
	}
	return host, nil
}
