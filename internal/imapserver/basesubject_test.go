package imapserver

import "testing"

func TestBaseSubject(t *testing.T) {
	cases := []struct {
		subject string
		base    string
		reply   bool
	}{
		{"hello", "hello", false},
		{"Re: Fwd: [list] hello (fwd)", "hello", true},
		{"RE: re:   spaced\tout  ", "spaced out", true},
		{"[fwd: Re: thing]", "thing", true},
		{"[list] hello", "hello", false},
		{"[list]", "[list]", false},
		{"Re[2]: counted", "counted", true},
		{"Fw: short", "short", true},
		{"Revenue report", "Revenue report", false},
		{"[a] [b] Re: [c] nested", "nested", true},
		{"hello (FWD) (fwd)", "hello", true},
	}
	for _, tc := range cases {
		base, reply := baseSubject(tc.subject)
		if base != tc.base || reply != tc.reply {
			t.Errorf("baseSubject(%q) = %q, %v; want %q, %v", tc.subject, base, reply, tc.base, tc.reply)
		}
	}
}
