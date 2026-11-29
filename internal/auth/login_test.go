package auth

import (
	"net"
	"strconv"
	"testing"
)

func TestStateOK(t *testing.T) {
	const want = "s3cret"
	cases := []struct {
		name string
		res  callbackResult
		ok   bool
	}{
		{"http matching state", callbackResult{state: want}, true},
		{"http empty state rejected (CSRF)", callbackResult{state: ""}, false},
		{"http wrong state rejected", callbackResult{state: "other"}, false},
		{"paste bare code (no state) trusted", callbackResult{state: "", viaPaste: true}, true},
		{"paste url matching state", callbackResult{state: want, viaPaste: true}, true},
		{"paste url wrong state rejected", callbackResult{state: "other", viaPaste: true}, false},
	}
	for _, c := range cases {
		if got := stateOK(c.res, want); got != c.ok {
			t.Errorf("%s: stateOK=%v, want %v", c.name, got, c.ok)
		}
	}
}

func TestCallbackCloseFreesThePort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close()
	redirect := "http://localhost:" + port + "/cb"
	for i := range 200 {
		cs, err := startCallback(redirect, "state", false)
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		cs.close()
	}
}
