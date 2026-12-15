package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// A long list is sent one page at a time, with the count of all rows, and a page past the end shows the last one.
func TestListsComeInPages(t *testing.T) {
	app := newTestApp(t, nil)
	for i := 1; i <= 120; i++ {
		ch := "web"
		if i%3 == 0 {
			ch = "mindwire"
		}
		if _, err := app.db.Exec(`INSERT INTO runs(id, channel, prompt, started_at) VALUES(?,?,?,?)`, i, ch, "p", now()); err != nil {
			t.Fatal(err)
		}
	}
	type page struct {
		Rows  []map[string]any `json:"rows"`
		Total int              `json:"total"`
		Page  int              `json:"page"`
		More  bool             `json:"more"`
	}
	get := func(p, size int, where string, args ...any) page {
		w := httptest.NewRecorder()
		writeJSON(w, app.paged(p, size, `SELECT id FROM runs`, where, "id DESC", args...))
		var out page
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err, w.Body.String())
		}
		return out
	}
	first := get(1, 50, "1=1")
	if first.Total != 120 || len(first.Rows) != 50 || !first.More || first.Rows[0]["id"] != float64(120) {
		t.Fatalf("first page: total %d, %d rows, more %v, first id %v", first.Total, len(first.Rows), first.More, first.Rows[0]["id"])
	}
	last := get(3, 50, "1=1")
	if len(last.Rows) != 20 || last.More || last.Rows[19]["id"] != float64(1) {
		t.Fatalf("last page: %d rows, more %v", len(last.Rows), last.More)
	}
	past := get(9, 50, "1=1")
	if past.Page != 3 || len(past.Rows) != 20 {
		t.Fatalf("a page past the end should show the last page, got page %d with %d rows", past.Page, len(past.Rows))
	}
	mw := get(1, 50, "channel=?", "mindwire")
	if mw.Total != 40 || len(mw.Rows) != 40 || mw.More {
		t.Fatalf("filtered: total %d, %d rows, more %v", mw.Total, len(mw.Rows), mw.More)
	}
	if e := get(1, 50, "channel=?", "nothing"); e.Total != 0 || len(e.Rows) != 0 || e.Page != 1 || e.More {
		t.Fatalf("empty: %+v", e)
	}
}
