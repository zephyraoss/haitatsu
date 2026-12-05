package mailparse

import (
	"reflect"
	"testing"
)

func TestHeaderBlockKeepsExactBytes(t *testing.T) {
	cases := map[string]string{
		"crlf":   "Subject: hi\r\nX-Folded: a\r\n\tb\r\n\r\n",
		"lf":     "Subject: hi\nX-Folded: a\n b\n\n",
		"single": "\r\n",
	}
	for name, header := range cases {
		raw := header + "body\r\n\r\nmore body\r\n"
		if got := string(HeaderBlock([]byte(raw))); got != header {
			t.Errorf("%s: HeaderBlock = %q, want %q", name, got, header)
		}
	}
}

func TestParseCollectsReferenceIDs(t *testing.T) {
	cases := []struct {
		header string
		want   []string
	}{
		{"References: <a@x> <b@x>\r\nIn-Reply-To: <c@x>\r\n", []string{"a@x", "b@x"}},
		{"In-Reply-To: <c@x> <d@x>\r\n", []string{"c@x"}},
		{"", []string{}},
	}
	for _, tc := range cases {
		metadata := Parse([]byte("Subject: hi\r\n" + tc.header + "\r\nbody\r\n"))
		if !reflect.DeepEqual(metadata.ReferenceIDs, tc.want) {
			t.Errorf("Parse(%q).ReferenceIDs = %v, want %v", tc.header, metadata.ReferenceIDs, tc.want)
		}
		if got := ReferenceIDsFromHeaders(metadata.Headers); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ReferenceIDsFromHeaders(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}
