package main

import (
	"log"
	"time"

	"golang.org/x/sys/unix"
)

func maintainGuestClock() {
	failed := false
	for {
		err := syncGuestClock()
		if err != nil && !failed {
			log.Printf("[firn-guestd] host clock unavailable: %v", err)
		}
		failed = err != nil
		time.Sleep(10 * time.Second)
	}
}

func syncGuestClock() error {
	start := time.Now()
	conn, err := DialVsockHost(2384)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(start.Add(time.Second)); err != nil {
		return err
	}
	if _, err := conn.Write([]byte{1}); err != nil {
		return err
	}
	target, err := clockTarget(conn, start, time.Now)
	if err != nil || target.IsZero() {
		return err
	}
	delta := time.Until(target)
	tv := unix.NsecToTimeval(target.UnixNano())
	if err := unix.Settimeofday(&tv); err != nil {
		return err
	}
	log.Printf("[firn-guestd] corrected guest clock by %s", delta)
	return nil
}
