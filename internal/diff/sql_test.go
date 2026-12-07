package diff

import (
	"errors"
	"strings"
	"testing"
)

func col(name, typ, decl string) column {
	return column{name: name, typ: typ, decl: decl}
}

func shape(cols ...column) schema {
	id := col("id", "int8", "bigint")
	return schema{encoding: "UTF8", cols: append([]column{id}, cols...), keys: []column{id}}
}

func TestSameShapeReportsEveryOneSidedColumn(t *testing.T) {
	err := sameShape(
		shape(col("a b", "text", "text"), col("keep", "text", "text"), col("z", "text", "text")),
		shape(col("keep", "text", "text"), col("extra", "text", "text")),
	)
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("want ErrUnsupported, got %v", err)
	}
	got := err.Error()
	for _, want := range []string{`"a b"`, `"z"`, `"extra"`, "only on the source", "only on the target"} {
		if !strings.Contains(got, want) {
			t.Errorf("error %q should mention %q", got, want)
		}
	}
}

func TestSameShapeHintsWhenNamesDifferOnlyByCase(t *testing.T) {
	err := sameShape(shape(col("Foo", "text", "text")), shape(col("foo", "text", "text")))
	if err == nil || !strings.Contains(err.Error(), "column names are case-sensitive") {
		t.Fatalf("got %v, want a case-sensitivity hint", err)
	}
	if !strings.Contains(err.Error(), `"Foo"`) || !strings.Contains(err.Error(), `"foo"`) {
		t.Errorf("error %q should quote both names", err)
	}
}

func TestSameShapeDoesNotHintUnrelatedOneSidedNames(t *testing.T) {
	err := sameShape(shape(col("a", "text", "text")), shape(col("b", "text", "text")))
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), "case-sensitive") {
		t.Errorf("unrelated names should not hint case-sensitivity: %v", err)
	}
}
