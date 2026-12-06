package main

import (
	"context"
	"strings"
	"testing"
)

func TestFieldType(t *testing.T) {
	for code, want := range map[string]string{
		`models.BooleanField(default=False, db_default=False)`:                                          "boolean, default false",
		"models.DecimalField(\n    max_digits=14, decimal_places=4, null=True\n)\nnext = 1":             "decimal(14,4), may be empty",
		"models.CharField(  # a (note\n    max_length=20, choices=Kind.choices, default=Kind.DRAFT,\n)": "text(20), one of Kind, default Kind.DRAFT",
		`models.ForeignKey("clouds.Currency", on_delete=models.PROTECT, null=True)`:                     "link to Currency, may be empty",
		`models.ForeignKey(to="self", on_delete=models.CASCADE)`:                                        "link to itself",
		`models.ManyToManyField(Tag)`:                                                                   "links to many Tag",
		`models.TextField(help_text="a, b) c", unique=True)`:                                            "text, unique",
		`models.JSONField(default=dict)`:                                                                "json, default dict",
		`models.DateTimeField(default=lambda: now())`:                                                   "date and time",
		`MoneyField(null=True)`:                                                                         "MoneyField, may be empty",
		`compute(1)`:                                                                                    "",
		`models.TextField(`:                                                                             "",
	} {
		if got := fieldType(code); got != want {
			t.Errorf("%s\n got %q\nwant %q", code, got, want)
		}
	}
}

func TestColumnTypesComeFromTheModel(t *testing.T) {
	r := newTestRepo(t)
	base := r.commit(map[string]string{
		"sales/models.py": "class Invoice(Base):\n    note = models.TextField(null=True)\n    gone = models.DateField()\n\nclass Line(Base):\n    other = models.TextField()\n",
		"a/models.py":     "class Step(Base):\n    rate = models.FloatField()\n", "b/models.py": "class Step(Base):\n    rate = models.IntegerField()\n",
		"sales/tests/test_models.py": "class Invoice(Base):\n    note = models.FloatField()\n",
	})
	head := r.commit(map[string]string{"sales/models.py": "class Invoice(Base):\n    note = models.TextField()\n    vat: bool = models.BooleanField(default=False)\n\nclass Line(Base):\n    other = models.TextField()\n"})
	ctx := context.Background()
	tree, err := loadTree(ctx, r.dir, base, head)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"Invoice", "Step", "sales invoice"}
	for _, c := range []struct {
		class, prefer, column string
		old                   bool
		want                  string
	}{
		{"Invoice", "", "vat", false, "boolean, default false"},
		{"Invoice", "", "vat", true, ""},
		{"Invoice", "", "note", true, "text, may be empty"},
		{"Invoice", "", "note", false, "text"},
		{"Invoice", "", "gone", true, "date"},
		{"Invoice", "", "other", false, ""},
		{"Step", "", "rate", false, ""},
		{"Step", "b/models.py", "rate", false, "integer"},
	} {
		if got := tree.columnType(ctx, tree.classes(ctx, names, c.old)[c.class], c.prefer, c.column, c.old); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
	if got := strings.Join([]string{shortType("decimal(14,4), may be empty"), shortType("text → boolean, default false")}, "|"); got != "decimal(14,4)|boolean" {
		t.Errorf("in the diagram: %s", got)
	}
}
