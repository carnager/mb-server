package importer

import (
	"reflect"
	"testing"

	"mb-server/internal/schema"
)

func TestParseRows(t *testing.T) {
	tab := &schema.Table{Name: "x", Columns: []schema.Column{
		{Name: "id", Kind: schema.Int}, {Name: "gid", Kind: schema.UUID}, {Name: "skip", Kind: schema.Ignore},
		{Name: "name", Kind: schema.Text}, {Name: "ok", Kind: schema.Bool}, {Name: "offs", Kind: schema.Array}}}
	gid := "0011aabb-0000-4000-8000-00000000000f"
	raw := []byte{0, 0x11, 0xaa, 0xbb, 0, 0, 0x40, 0, 0x80, 0, 0, 0, 0, 0, 0, 0x0f}
	got, err := parseRows(tab, 5, []byte("7\t"+gid+"\tzz\ta\\tb\\\\c\\n\tt\t{1,2}\n8\t"+gid+"\t\\N\t\\N\tf\t{}\n"))
	want := []any{int64(7), raw, "a\tb\\c\n", int64(1), "1,2", int64(8), raw, nil, int64(0), ""}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, %v", got, err)
	}
	for _, bad := range []string{"7\t" + gid + "\n", "7\t" + gid + "\tz\ta\tt\t{}\textra\n", "x\t" + gid + "\tz\ta\tt\t{}\n", "7\tnope\tz\ta\tt\t{}\n"} {
		if _, err := parseRows(tab, 5, []byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestSkipRowsWithoutRequiredValue(t *testing.T) {
	tab := &schema.Table{Name: "x", Columns: []schema.Column{{Name: "id", Kind: schema.Int}, {Name: "rating", Kind: schema.Int, Required: true}}}
	got, err := parseRows(tab, 2, []byte("1\t\\N\n2\t80\n3\t\\N\n"))
	if want := []any{int64(2), int64(80)}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
}
