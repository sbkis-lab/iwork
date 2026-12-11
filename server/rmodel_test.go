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
		`models.CharField(max_length=16, choices=config.OfferLineKind.choices())`:                       "text(16), one of OfferLineKind",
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

func TestANewTableShowsAllItsFields(t *testing.T) {
	r := newTestRepo(t)
	base := r.commit(map[string]string{"bills/models.py": "class Other(Base):\n    x = models.TextField()\n"})
	head := r.commit(map[string]string{"bills/models.py": "class BillCollection(Base):\n    origin = models.CharField(max_length=20)\n    return_url = models.URLField()\n    amount = models.DecimalField(\n        max_digits=14, decimal_places=4,\n    )\n    bill = models.ForeignKey(\"Bill\", on_delete=models.CASCADE)\n    tags = models.ManyToManyField(\"Tag\")\n    payer = models.ForeignKey(\"Payer\", on_delete=models.CASCADE)\n\n    class Meta:\n        constraint = models.UniqueConstraint(fields=[\"bill\"], name=\"one\")\n\n    def paid(self):\n        done = models.BooleanField()\n\nclass Other(Base):\n    x = models.TextField()\n"})
	ctx := context.Background()
	tree, err := loadTree(ctx, r.dir, base, head)
	if err != nil {
		t.Fatal(err)
	}
	listed := []TableColumn{{Name: "origin / return_url", Change: "added"}, {Name: "BillCollection.payer_id", Change: "added"}}
	cols, more := withModelFields(ctx, tree, tree.classes(ctx, []string{"BillCollection"}, false)["BillCollection"], "", listed, 3)
	var got []string
	for _, k := range cols {
		got = append(got, k.Name+": "+k.Type)
	}
	if want := "origin / return_url: |BillCollection.payer_id: |amount: decimal(14,4)|bill: link to Bill"; strings.Join(got, "|") != want || more != 1 {
		t.Errorf("%q, %d more", got, more)
	}
}

func TestTwoClassesOfANameGiveNoFields(t *testing.T) {
	r := newTestRepo(t)
	base := r.commit(map[string]string{"x.py": "\n"})
	head := r.commit(map[string]string{"a/models.py": "class Account(Base):\n    a = models.TextField()\n", "b/models.py": "class Account(Base):\n    b = models.TextField()\n"})
	ctx := context.Background()
	tree, err := loadTree(ctx, r.dir, base, head)
	if err != nil {
		t.Fatal(err)
	}
	at := tree.classes(ctx, []string{"Account"}, false)["Account"]
	if cols, _ := withModelFields(ctx, tree, at, "", nil, 0); len(cols) != 0 {
		t.Errorf("guessed: %+v", cols)
	}
	if cols, _ := withModelFields(ctx, tree, at, "b/models.py", nil, 0); len(cols) != 1 || cols[0].Name != "b" || cols[0].Change != "added" {
		t.Errorf("the file the agent named: %+v", cols)
	}
}
