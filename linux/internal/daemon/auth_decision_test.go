package daemon

import "testing"

func TestWindowsAuthorization(t *testing.T) {
	for _, test := range []struct {
		name    string
		peer    Peer
		console uint32
		active  bool
		allowed bool
		reason  string
	}{
		{"system", Peer{LocalSystem: true}, 1, false, true, "root"},
		{"elevated administrator", Peer{Administrator: true, Elevated: true}, 1, false, true, "root"},
		{"Wayveil group", Peer{WayveilGroup: true, SessionID: 2}, 1, true, true, "group"},
		{"local console", Peer{SessionID: 1}, 1, true, true, "session"},
		{"unelevated administrator in RDP", Peer{Administrator: true, SessionID: 2}, 1, true, false, "forbidden"},
		{"unelevated administrator in console", Peer{Administrator: true, SessionID: 1}, 1, true, true, "session"},
		{"inactive console", Peer{SessionID: 1}, 1, false, false, "forbidden"},
		{"no console", Peer{SessionID: ^uint32(0)}, ^uint32(0), true, false, "forbidden"},
		{"foreign session", Peer{SessionID: 2}, 1, true, false, "forbidden"},
	} {
		t.Run(test.name, func(t *testing.T) {
			allowed, reason := authorizeWindows(test.peer, test.console, test.active)
			if allowed != test.allowed || reason != test.reason {
				t.Fatalf("authorization = %t, %q; want %t, %q", allowed, reason, test.allowed, test.reason)
			}
		})
	}
}
