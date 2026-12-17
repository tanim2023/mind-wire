package main

import (
	"fmt"
	"strings"
)

// listPage is how many memories one page of the list holds: it has to fit in one tool result.
const listPage = 30

// List gives every memory as one short line, a page at a time, so the whole of memory can be looked over
// without reading the database. kind "" means every kind; dead adds the superseded ones.
func (m *Memory) List(kind string, dead bool, page int) string {
	where, args := "1=1", []any{}
	if kind != "" {
		where += " AND kind=?"
		args = append(args, kind)
	}
	if !dead {
		where += " AND status='active'"
	}
	var total int
	m.app.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE `+where, args...).Scan(&total)
	if total == 0 {
		return "no memory matches."
	}
	pages := (total + listPage - 1) / listPage
	page = min(max(page, 1), pages)
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d memories, page %d of %d.", total, page, pages)
	if kind == "" {
		var parts []string
		for _, r := range m.app.q(`SELECT kind, COUNT(*) AS n FROM nodes WHERE `+where+` GROUP BY kind ORDER BY n DESC, kind`, args...) {
			parts = append(parts, fmt.Sprintf("%v %v", r["kind"], r["n"]))
		}
		sb.WriteString(" By kind: " + strings.Join(parts, ", ") + ".")
	}
	sb.WriteString("\nEach line: #id [kind] name · connections · use · last change. Read one in full by giving its id in node_ids with depth 0.\n")
	rows, err := m.app.db.Query(`SELECT id, kind, title, status, recalls, helped, misled, substr(updated_at,1,10), LENGTH(body),
		(SELECT COUNT(*) FROM edges e WHERE e.src=nodes.id OR e.dst=nodes.id) FROM nodes WHERE `+where+` ORDER BY kind, id LIMIT ? OFFSET ?`,
		append(args, listPage, (page-1)*listPage)...)
	if err != nil {
		return "error: " + err.Error()
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var k, title, status, at string
		var recalls, helped, misled, size, links int
		rows.Scan(&id, &k, &title, &status, &recalls, &helped, &misled, &at, &size, &links)
		use := fmt.Sprintf("recalled %d", recalls)
		if helped > 0 {
			use += fmt.Sprintf(", helped %d", helped)
		}
		if misled > 0 {
			use += fmt.Sprintf(", misled %d", misled)
		}
		if status != "active" {
			title += " (" + status + ")"
		}
		fmt.Fprintf(&sb, "#%d [%s] %s · %d links · %s · %s\n", id, k, clip(title, 70), links, use, at)
	}
	if page < pages {
		fmt.Fprintf(&sb, "More: ask for page %d.\n", page+1)
	}
	return sb.String()
}

// Audit lists what in the graph looks out of order, so a clean-up starts from the findings instead of a search for them.
func (m *Memory) Audit() string {
	const most = 15
	var sb strings.Builder
	section := func(title, query string, line func(map[string]any) string) {
		rows := m.app.q(query)
		if len(rows) == 0 {
			return
		}
		fmt.Fprintf(&sb, "%s (%d):\n", title, len(rows))
		for i, r := range rows {
			if i == most {
				fmt.Fprintf(&sb, "  … and %d more\n", len(rows)-most)
				break
			}
			sb.WriteString("  " + line(r) + "\n")
		}
	}
	node := func(r map[string]any) string {
		return fmt.Sprintf("#%v [%v] %v", r["id"], r["kind"], clip(fmt.Sprint(r["title"]), 80))
	}
	section("Active memories with no connection",
		`SELECT id, kind, title FROM nodes n WHERE status='active' AND NOT EXISTS (SELECT 1 FROM edges e WHERE e.src=n.id OR e.dst=n.id) ORDER BY id`, node)
	section("Connections that touch a superseded memory (remove them, or point them at the memory that replaced it)",
		`SELECT e.src, e.dst, e.rel, CASE WHEN a.status!='active' THEN a.id ELSE b.id END AS old FROM edges e
		 JOIN nodes a ON a.id=e.src JOIN nodes b ON b.id=e.dst WHERE a.status='superseded' OR b.status='superseded' ORDER BY e.src, e.dst`,
		func(r map[string]any) string {
			return fmt.Sprintf("#%v -[%v]-> #%v   (#%v is superseded)", r["src"], r["rel"], r["dst"], r["old"])
		})
	section("The same relation stored in both directions (one of the two is usually wrong)",
		`SELECT e.src, e.dst, e.rel FROM edges e JOIN edges f ON f.src=e.dst AND f.dst=e.src AND f.rel=e.rel WHERE e.src < e.dst ORDER BY e.src`,
		func(r map[string]any) string { return fmt.Sprintf("#%v <-[%v]-> #%v", r["src"], r["rel"], r["dst"]) })
	section("Memories with the same name",
		`SELECT MIN(id) AS id, kind, title, GROUP_CONCAT(id, ', #') AS ids FROM nodes WHERE status='active' GROUP BY kind, LOWER(TRIM(title)) HAVING COUNT(*) > 1 ORDER BY id`,
		func(r map[string]any) string {
			return fmt.Sprintf("#%v [%v] %v", r["ids"], r["kind"], clip(fmt.Sprint(r["title"]), 80))
		})
	section("Memories marked as often misleading",
		`SELECT id, kind, title FROM nodes WHERE status='active' AND misled >= 3 AND misled > helped ORDER BY misled DESC`, node)
	section("Very long memories (a memory should hold one thing; consider splitting)",
		`SELECT id, kind, title FROM nodes WHERE status='active' AND LENGTH(body) > 2500 ORDER BY LENGTH(body) DESC`, node)
	if sb.Len() == 0 {
		return "the audit found nothing out of order: every active memory is connected, no connection touches a superseded memory, and there are no duplicates."
	}
	return "Found by the audit. These are candidates to check, not errors to fix blindly:\n" + sb.String()
}
