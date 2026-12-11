// Package schema holds the Spanner DDL (GoogleSQL dialect). The files are
// copied from docs/DESIGN.md, "Spanner schema"; change both together.
package schema

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

// Files holds the numbered migration files, applied in name order.
//
//go:embed *.sql
var Files embed.FS

// Statements returns every DDL statement in order, with comments removed and
// without trailing semicolons: the form Spanner's UpdateDatabaseDdl takes.
func Statements() ([]string, error) {
	names, err := fs.Glob(Files, "*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	var out []string
	for _, name := range names {
		data, err := Files.ReadFile(name)
		if err != nil {
			return nil, err
		}
		stmts := Split(string(data))
		if len(stmts) == 0 {
			return nil, fmt.Errorf("schema: %s has no statements", name)
		}
		out = append(out, stmts...)
	}
	return out, nil
}

// Split breaks a DDL script into statements. It strips "--" comments and
// splits on semicolons; the schema has no string literal containing either.
func Split(script string) []string {
	var b strings.Builder
	for _, line := range strings.Split(script, "\n") {
		if i := strings.Index(line, "--"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimRight(line, " \t\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	var out []string
	for _, s := range strings.Split(b.String(), ";") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
