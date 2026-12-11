package main

import (
	"context"
	"testing"
)

func TestChoicesShowTheirValues(t *testing.T) {
	r := newTestRepo(t)
	base := r.commit(map[string]string{"x.py": "x = 1\n"})
	head := r.commit(map[string]string{
		"config.py": "class OfferLineKind(SelectionBaseClass):\n    \"\"\"What a line gives.\"\"\"\n\n    FEATURE = \"feature\"\n    UNITS = \"units\"\n    LIMIT = 'limit'\n\n    @classmethod\n    def choices(cls):\n        return [(cls.FEATURE, \"Feature\")]\n\nOTHER = \"no\"\n",
		"models.py": "class Status(models.TextChoices):\n    OPEN = \"open\", _(\"Open\")\n    PAID = \"paid\", _(\"Paid\")\n",
	})
	ctx := context.Background()
	tree, err := loadTree(ctx, r.dir, base, head)
	if err != nil {
		t.Fatal(err)
	}
	for typ, want := range map[string]string{
		"text(16), one of OfferLineKind":                         "text(16), one of feature | units | limit",
		"text(8), one of Status, default x":                      "text(8), one of open | paid, default x",
		"text, one of Missing":                                   "text, one of Missing",
		"text(4), one of Status → text(9), one of OfferLineKind": "text(4), one of open | paid → text(9), one of feature | units | limit",
	} {
		if got := tree.withChoices(ctx, typ, false); got != want {
			t.Errorf("%s\n got %q\nwant %q", typ, got, want)
		}
	}
	if got := shortType("text(16), one of feature | units | limit, default feature"); got != "feature | units | limit" {
		t.Errorf("in the diagram: %q", got)
	}
}
