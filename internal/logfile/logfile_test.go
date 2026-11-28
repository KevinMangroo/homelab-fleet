package logfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRotates(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.log")
	l, err := Open(p, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"aaaa\n", "bbbb\n", "cccc\n"} { // the third write crosses 10 bytes
		if _, err := l.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	l.f.Close()
	cur, _ := os.ReadFile(p)
	old, _ := os.ReadFile(p + ".1")
	if string(cur) != "cccc\n" || string(old) != "aaaa\nbbbb\n" {
		t.Fatalf("cur=%q old=%q", cur, old)
	}
}
