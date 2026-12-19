package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// AUTO_RESUME_AFTER is off (zero) or a minute at least: a shorter wait
// would lift a contract whose prices have barely come back.
func TestAutoResumeAfterIsOffOrAMinuteAtLeast(t *testing.T) {
	for after, ok := range map[time.Duration]bool{
		0: true, time.Minute: true, 3 * time.Minute: true,
		time.Second: false, 59 * time.Second: false, -time.Minute: false,
	} {
		s := settings{AutoResumeAfter: after}
		if refused := strings.Contains(fmt.Sprint(s.Validate()), "AUTO_RESUME_AFTER"); refused == ok {
			t.Errorf("AUTO_RESUME_AFTER %s: refused %v, want %v", after, refused, !ok)
		}
	}
}
