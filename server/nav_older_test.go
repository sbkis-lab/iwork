package main

import (
	"fmt"
	"testing"
)

func TestTheSidebarListsThePagesTaskWithoutOpeningTheOlder(t *testing.T) {
	b := &board{}
	for i := range 12 {
		b.Loose = append(b.Loose, unit{Kind: "task", ID: fmt.Sprint("t", i)})
	}
	if v := b.nav("/", "", ""); len(v.Loose) != navLooseShown || len(v.Older) != 12-navLooseShown {
		t.Fatalf("%d shown, %d older", len(v.Loose), len(v.Older))
	}
	v := b.nav("/t/t10", "", "t10")
	if n := len(v.Loose); n != navLooseShown+1 || v.Loose[n-1].ID != "t10" || !v.Loose[n-1].Current || len(v.Older) != 11-navLooseShown {
		t.Fatalf("an older task's page: %+v, older %+v", v.Loose, v.Older)
	}
	if b.Loose[navLooseShown].ID != "t8" || b.Loose[10].Current {
		t.Error("the board itself is as it was")
	}
}
