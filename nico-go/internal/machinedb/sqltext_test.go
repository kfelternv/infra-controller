package machinedb

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const coreSrc = "../../../crates"

// rustLineContinuation is a backslash at the end of a line in a Rust string
// literal: it and the next line's leading whitespace are not in the string.
var rustLineContinuation = regexp.MustCompile(`\\\n[ \t]*`)

func coreSources(t *testing.T) string {
	t.Helper()
	var all strings.Builder
	for _, name := range []string{
		"api-db/src/machine.rs", "api-db/src/managed_host.rs", "api-db/src/power_options.rs",
		"api-db/src/health_history.rs", "api-db/src/machine_interface.rs", "api-model/src/hardware_info.rs",
	} {
		b, err := os.ReadFile(filepath.Join(coreSrc, name))
		if os.IsNotExist(err) {
			t.Skipf("Core's Rust sources are not next to this module: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
	}
	src := rustLineContinuation.ReplaceAllString(all.String(), "")
	return strings.ReplaceAll(src, `\"`, `"`)
}

// stringLiterals returns the string literals in expr, the operands of a
// concatenation separately.
func stringLiterals(expr ast.Expr, out *[]string) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			s, err := strconv.Unquote(e.Value)
			if err != nil {
				panic(err)
			}
			*out = append(*out, s)
		}
	case *ast.BinaryExpr:
		stringLiterals(e.X, out)
		stringLiterals(e.Y, out)
	case *ast.ParenExpr:
		stringLiterals(e.X, out)
	case *ast.SliceExpr:
		// `...`[1:] drops the newline that opens a raw literal.
		var inner []string
		stringLiterals(e.X, &inner)
		for _, s := range inner {
			*out = append(*out, s[1:])
		}
	}
}

// TestSQLMatchesCore checks that every SQL constant in queries.go and every
// fragment pushed onto a query builder appears verbatim in Core's sources.
// Text Core assembles with format! or concat! is checked piece by piece.
func TestSQLMatchesCore(t *testing.T) {
	core := coreSources(t)
	fset := token.NewFileSet()
	checked := 0
	check := func(pos token.Pos, text string) {
		t.Helper()
		for _, piece := range pieces(text) {
			if piece == "" {
				continue
			}
			checked++
			if !strings.Contains(core, piece) {
				t.Errorf("%s: not in Core's sources: %q", fset.Position(pos), piece)
			}
		}
	}
	for _, name := range []string{"queries.go", "machine.go", "managed_host.go", "setters.go", "get_or_create.go", "requests.go"} {
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for i, id := range n.Names {
					if strings.HasPrefix(id.Name, "sql") && i < len(n.Values) {
						var lits []string
						stringLiterals(n.Values[i], &lits)
						for _, lit := range lits {
							check(id.Pos(), lit)
						}
					}
				}
			case *ast.CallExpr:
				callee := ""
				switch f := n.Fun.(type) {
				case *ast.SelectorExpr:
					callee = f.Sel.Name
				case *ast.Ident:
					callee = f.Name
				}
				if callee == "push" || callee == "newQueryBuilder" {
					var lits []string
					stringLiterals(n.Args[0], &lits)
					for _, lit := range lits {
						check(n.Pos(), lit)
					}
				}
			}
			return true
		})
	}
	if checked < 60 {
		t.Errorf("only %d SQL fragments were checked", checked)
	}
}

// pieces splits text where Core's source has something other than the text
// itself: format! and concat! arguments, and sqlx's own savepoint names.
func pieces(text string) []string {
	switch {
	case strings.HasPrefix(text, "INSERT INTO power_options"):
		// format!("... RETURNING {}", PowerOptions::db_table_columns())
		head, columns, _ := strings.Cut(text, "RETURNING ")
		return append([]string{head + "RETURNING "}, strings.Split(columns, ", ")...)
	case strings.HasSuffix(text, "_sqlx_savepoint_1"):
		return nil // sqlx's nested transaction, not Core text
	case text == sqlModifyDpfState:
		// The one deliberate difference: a cast that states the bind's type.
		return []string{strings.Replace(text, "$1::boolean", "$1", 1)}
	case text == sqlUpdateHealthHistoryObjectIDs:
		// concat!("UPDATE ", $table, " SET object_id=$1 WHERE object_id=$2")
		return []string{"machine_health_history", " SET object_id=$1 WHERE object_id=$2"}
	}
	return []string{text}
}

// TestPowerOptionsColumns pins the RETURNING list to the PowerOptions
// struct's field order, which is what db_table_columns() expands to.
func TestPowerOptionsColumns(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(coreSrc, "api-model/src/power_manager.rs"))
	if os.IsNotExist(err) {
		t.Skipf("Core's Rust sources are not next to this module: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(string(b), "pub struct PowerOptions {")
	if !ok {
		t.Fatal("PowerOptions struct not found")
	}
	body, _, _ = strings.Cut(body, "\n}")
	var fields []string
	for _, m := range regexp.MustCompile(`(?m)^\s*pub (\w+):`).FindAllStringSubmatch(body, -1) {
		fields = append(fields, m[1])
	}
	_, columns, _ := strings.Cut(sqlCreatePowerOptions, "RETURNING ")
	if got := strings.Join(fields, ", "); got != columns {
		t.Errorf("PowerOptions fields = %s\nRETURNING list   = %s", got, columns)
	}
}

// TestSQLTemplatesMatchCore checks the embedded templates are Core's files.
func TestSQLTemplatesMatchCore(t *testing.T) {
	theirs, err := os.ReadDir(filepath.Join(coreSrc, "api-db/src/sql"))
	if os.IsNotExist(err) {
		t.Skipf("Core's Rust sources are not next to this module: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	ours, err := sqlFiles.ReadDir("sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(ours) != len(theirs) {
		t.Errorf("%d embedded SQL files, Core has %d", len(ours), len(theirs))
	}
	for _, entry := range theirs {
		want, err := os.ReadFile(filepath.Join(coreSrc, "api-db/src/sql", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := sqlFiles.ReadFile("sql/" + entry.Name()); err != nil || string(got) != string(want) {
			t.Errorf("sql/%s differs from Core's file (%v)", entry.Name(), err)
		}
	}
}

// TestReplaceSQL pins queries::replace_sql: comment and blank lines are
// dropped, lines trimmed and joined by one space, placeholders replaced or
// dropped.
func TestReplaceSQL(t *testing.T) {
	in := "  SELECT a,\r\n\n   -- note\n  __X__\n  __Y__\n FROM t  \n"
	got := replaceSQL(in, func(line string) (string, bool) {
		switch line {
		case "__X__":
			return "b", true
		case "__Y__":
			return "", false
		}
		return line, true
	})
	if got != "SELECT a, b FROM t" {
		t.Errorf("replaceSQL = %q", got)
	}
	for _, history := range []bool{false, true} {
		for _, q := range []string{machineSnapshots(history), managedHosts(history, HardwareInfoFull), managedHosts(history, HardwareInfoWithoutComponents)} {
			if strings.Contains(q, "__HISTORY") || strings.Contains(q, "__TOPOLOGY") {
				t.Errorf("placeholder left in query (history %v)", history)
			}
			if strings.Contains(q, "machine_state_history") != history {
				t.Errorf("history %v: query history join presence is wrong", history)
			}
		}
	}
	if !strings.Contains(managedHosts(false, HardwareInfoWithoutComponents), "cpu_info,block_devices") || strings.Contains(managedHosts(false, HardwareInfoFull), "cpu_info,block_devices") {
		t.Error("hardware info scope does not select the topology snippet")
	}
}
