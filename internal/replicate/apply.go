package replicate

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/bzip2"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"mb-server/internal/importer"
	"mb-server/internal/schema"
)

// change is one changed row, in the order of the stored columns.
type change struct {
	table    *schema.Table
	seq, xid int64
	old, new []any // nil when the row was not, or is no longer, there
}

type packet struct {
	sequence  int
	timestamp string
	changes   []change // in the order to apply them
}

// readPacket reads the changes to our tables from a packet of the second
// version of the format (-v2.tar.bz2).
func readPacket(b []byte, tables map[string]*schema.Table) (*packet, error) {
	p := &packet{}
	info := map[string]string{}
	seen := false
	tr := tar.NewReader(bzip2.NewReader(bytes.NewReader(b)))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Name == "mbdump/pending_data" {
			seen = true
			if p.changes, err = readChanges(tr, tables); err != nil {
				return nil, err
			}
		} else if path.Dir(h.Name) == "." {
			text, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			info[h.Name] = strings.TrimSpace(string(text))
		}
	}
	if s := info["SCHEMA_SEQUENCE"]; s != strconv.Itoa(schema.Sequence) {
		return nil, fmt.Errorf("it is for schema %s, this version of mb-server for %d: install a newer mb-server and import new dumps", s, schema.Sequence)
	}
	if !seen {
		return nil, errors.New("it holds no pending_data")
	}
	p.timestamp = info["TIMESTAMP"]
	var err error
	p.sequence, err = strconv.Atoi(info["REPLICATION_SEQUENCE"])
	return p, err
}

func readChanges(r io.Reader, tables map[string]*schema.Table) ([]change, error) {
	var list []change
	last := map[int64]int64{} // the last change of each transaction
	in := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := in.ReadBytes('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil && err != io.EOF {
			return nil, err
		}
		// seqid, tablename, op, xid, olddata, newdata, ...
		f := bytes.Split(bytes.TrimSuffix(line, []byte{'\n'}), []byte{'\t'})
		if len(f) < 6 {
			return nil, fmt.Errorf("bad row %.200q", line)
		}
		var c change
		if c.seq, err = strconv.ParseInt(string(f[0]), 10, 64); err != nil {
			return nil, err
		}
		if c.xid, err = strconv.ParseInt(string(f[3]), 10, 64); err != nil {
			return nil, err
		}
		last[c.xid] = max(last[c.xid], c.seq)
		space, name, _ := strings.Cut(string(f[1]), ".")
		if c.table = tables[name]; c.table == nil || space != "musicbrainz" && space != "cover_art_archive" {
			continue
		}
		if c.old, err = readRow(c.table, f[4]); err == nil {
			c.new, err = readRow(c.table, f[5])
		}
		if err != nil {
			return nil, fmt.Errorf("%s, change %d: %w", f[1], c.seq, err)
		}
		list = append(list, c)
	}
	// As the official server does it: the transactions by their last change.
	slices.SortFunc(list, func(a, b change) int {
		return cmp.Or(cmp.Compare(last[a.xid], last[b.xid]), cmp.Compare(a.seq, b.seq))
	})
	return list, nil
}

func readRow(t *schema.Table, field []byte) ([]any, error) {
	if string(field) == `\N` {
		return nil, nil
	}
	d := json.NewDecoder(strings.NewReader(importer.Unescape(field)))
	d.UseNumber()
	var row map[string]any
	if err := d.Decode(&row); err != nil {
		return nil, err
	}
	var out []any
	for _, c := range t.Stored() {
		v, ok := row[c.Name]
		if !ok {
			return nil, fmt.Errorf("column %s is missing", c.Name)
		}
		v, err := value(c.Kind, v)
		if err != nil {
			return nil, fmt.Errorf("column %s: %w", c.Name, err)
		}
		if v == nil && c.Required {
			return nil, nil
		}
		out = append(out, v)
	}
	return out, nil
}

// value turns a value as JSON has it into what the import stores.
func value(kind byte, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch v := v.(type) {
	case json.Number:
		if kind == schema.Int {
			return v.Int64()
		}
	case bool:
		if kind == schema.Bool {
			if v {
				return int64(1), nil
			}
			return int64(0), nil
		}
	case string:
		switch kind {
		case schema.Text:
			return v, nil
		case schema.UUID:
			return importer.ParseUUID(v)
		case schema.Time: // 2026-12-30T00:21:21.88+00:00
			return strings.TrimSuffix(strings.Replace(v, "T", " ", 1), ":00"), nil
		}
	case []any:
		if kind == schema.Array {
			var s []string
			for _, n := range v {
				s = append(s, fmt.Sprint(n))
			}
			return strings.Join(s, ","), nil
		}
	}
	return nil, fmt.Errorf("unexpected value %v", v)
}

type ids map[int64]bool

func (s ids) add(v any) {
	if id, ok := v.(int64); ok {
		s[id] = true
	}
}

// apply makes the changes of a packet, all or none.
func apply(ctx context.Context, db *sql.DB, p *packet) (rows int, err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmts := map[string]*sql.Stmt{}
	exec := func(query string, args ...any) (int64, error) {
		st := stmts[query]
		if st == nil {
			if st, err = tx.PrepareContext(ctx, query); err != nil {
				return 0, fmt.Errorf("%s: %w", query, err)
			}
			stmts[query] = st
		}
		res, err := st.ExecContext(ctx, args...)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", query, err)
		}
		return res.RowsAffected()
	}

	media, artists, releases := ids{}, ids{}, ids{}
	credits, renamed := ids{}, ids{} // whose releases have to be found
	for _, c := range p.changes {
		if reflect.DeepEqual(c.old, c.new) {
			continue // only in columns we don't have, such as edits_pending
		}
		rows++
		if err := change1(exec, c); err != nil {
			return 0, fmt.Errorf("%s, change %d: %w", c.table.Name, c.seq, err)
		}
		// What the derived and search tables are made from.
		note := func(set ids, column string, when ...string) {
			i := column1(c.table, column)
			differs := c.old == nil || c.new == nil
			for _, w := range when {
				w := column1(c.table, w)
				differs = differs || !reflect.DeepEqual(c.old[w], c.new[w])
			}
			if differs {
				for _, row := range [][]any{c.old, c.new} {
					if row != nil {
						set.add(row[i])
					}
				}
			}
		}
		switch c.table.Name {
		case "track":
			note(media, "medium", "medium", "position", "length", "is_data_track")
		case "medium":
			note(media, "id", "format")
		case "artist":
			note(artists, "id", "name", "sort_name")
			note(renamed, "id", "name")
		case "artist_alias":
			note(artists, "artist", "artist", "name", "sort_name")
		case "artist_credit_name":
			note(artists, "artist", "artist", "name")
			note(credits, "artist_credit", "artist_credit", "artist")
		case "artist_credit":
			note(credits, "id", "name")
		case "release":
			note(releases, "id", "name", "artist_credit")
		}
	}

	for i, set := range []ids{media, artists, releases} {
		table := schema.Changed[i]
		if _, err := exec("DELETE FROM " + table); err != nil {
			return 0, err
		}
		for _, id := range slices.Sorted(maps.Keys(set)) {
			if _, err := exec("INSERT INTO "+table+" VALUES (?)", id); err != nil {
				return 0, err
			}
		}
	}
	for id := range credits {
		if _, err := exec("INSERT OR IGNORE INTO changed_release SELECT id FROM release WHERE artist_credit = ?", id); err != nil {
			return 0, err
		}
	}
	for id := range renamed {
		if _, err := exec(`INSERT OR IGNORE INTO changed_release SELECT r.id FROM artist_credit_name n
			CROSS JOIN release r ON r.artist_credit = n.artist_credit WHERE n.artist = ?`, id); err != nil {
			return 0, err
		}
	}
	for _, s := range schema.Refresh() {
		if _, err := exec(s); err != nil {
			return 0, err
		}
	}
	for k, v := range map[string]string{"replication_sequence": strconv.Itoa(p.sequence), "timestamp": p.timestamp} {
		if _, err := exec("INSERT OR REPLACE INTO mb_server_meta VALUES (?, ?)", k, v); err != nil {
			return 0, err
		}
	}
	return rows, tx.Commit()
}

func column1(t *schema.Table, name string) int {
	return slices.IndexFunc(t.Stored(), func(c schema.Column) bool { return c.Name == name })
}

// change1 makes one change. A row that should be there and is not, or the
// other way round, ends up as the packet has it.
func change1(exec func(string, ...any) (int64, error), c change) error {
	var where []string
	var key []any
	columns := c.table.Stored()
	for i, col := range columns {
		if col.PK && c.old != nil {
			where = append(where, fmt.Sprintf("%q = ?", col.Name))
			key = append(key, c.old[i])
		}
	}
	if c.new == nil {
		_, err := exec(fmt.Sprintf("DELETE FROM %q WHERE %s", c.table.Name, strings.Join(where, " AND ")), key...)
		return err
	}
	if c.old != nil {
		var set []string
		var args []any
		for i, col := range columns {
			if !reflect.DeepEqual(c.old[i], c.new[i]) {
				set = append(set, fmt.Sprintf("%q = ?", col.Name))
				args = append(args, c.new[i])
			}
		}
		n, err := exec(fmt.Sprintf("UPDATE OR REPLACE %q SET %s WHERE %s", c.table.Name, strings.Join(set, ", "), strings.Join(where, " AND ")), append(args, key...)...)
		if err != nil || n > 0 {
			return err
		}
	}
	_, err := exec(fmt.Sprintf("INSERT OR REPLACE INTO %q VALUES (?%s)", c.table.Name, strings.Repeat(", ?", len(columns)-1)), c.new...)
	return err
}
