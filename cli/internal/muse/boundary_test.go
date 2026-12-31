package muse

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestWakeThrottle(t *testing.T) {
	for _, status := range []int{429, 503} {
		a := fakeAPI(t)
		calls := 0
		a.http.Transport = roundTrip(func(r *http.Request) *http.Response {
			calls++
			res := reply(status, "")
			res.Header.Set("Retry-After", "500")
			return res
		})
		for range 2 {
			if a.wakeVM(t.Context(), "vm") == nil {
				t.Fatal("rate limit")
			}
		}
		var saved state
		raw, err := readPrivate(a.path)
		must(t, err)
		must(t, json.Unmarshal(raw, &saved))
		if calls != 1 || saved.WakeAfter < time.Now().Unix()+499 {
			t.Fatal("wake retried too early")
		}
	}
}
