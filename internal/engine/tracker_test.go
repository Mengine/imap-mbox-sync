package engine

import (
	"fmt"
	"testing"
)

func TestTracker(t *testing.T) {
	tr := newTracker(100, 5)
	for i := int64(0); i < 5; i++ {
		tr.add(5+i, 200+i*100)
	}
	check := func(wantOff, wantSeq int64, wantBeyond string) {
		t.Helper()
		tr.snapshot(func(off, seq int64, beyond []int64, disp int64) {
			if off != wantOff || seq != wantSeq || fmt.Sprint(beyond) != wantBeyond || disp != 9 {
				t.Fatalf("got off=%d seq=%d beyond=%v disp=%d", off, seq, beyond, disp)
			}
		})
	}
	check(100, 5, "[]")
	tr.finish(7, nil)
	tr.finish(6, nil)
	check(100, 5, "[6 7]")
	tr.finish(5, nil)
	check(400, 8, "[]")
	tr.finish(9, nil)
	check(400, 8, "[9]")
	tr.finish(8, nil)
	check(600, 10, "[]")
}
