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

// Migration is one numbered file: a set of DDL statements applied together.
type Migration struct {
	// Name is the file name, e.g. 0001_init.sql. It is what the store records
	// once the migration has been applied, so never rename a released file.
	Name string
	// Statements are the file's DDL statements in order, with comments
	// removed and without trailing semicolons: the form Spanner's
	// UpdateDatabaseDdl takes.
	Statements []string
}

// Migrations returns the numbered files in the order they are applied. To
// change the schema, add the next numbered file; do not edit one that has
// been applied to a real database.
func Migrations() ([]Migration, error) {
	names, err := fs.Glob(Files, "*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	var out []Migration
	for _, name := range names {
		data, err := Files.ReadFile(name)
		if err != nil {
			return nil, err
		}
		stmts := Split(string(data))
		if len(stmts) == 0 {
			return nil, fmt.Errorf("schema: %s has no statements", name)
		}
		out = append(out, Migration{Name: name, Statements: stmts})
	}
	return out, nil
}

// Statements returns every DDL statement of every migration, in order.
func Statements() ([]string, error) {
	migrations, err := Migrations()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range migrations {
		out = append(out, m.Statements...)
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
