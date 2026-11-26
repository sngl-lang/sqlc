// Package analyze runs sqlc's analysis as a library: what a codegen plugin
// is handed for each SQL package of a configuration, with nothing generated
// and nothing written. Errors come back as values rather than on standard
// error.
package analyze

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sqlc-dev/sqlc/internal/compiler"
	"github.com/sqlc-dev/sqlc/internal/config"
	"github.com/sqlc-dev/sqlc/internal/engine/dolphin"
	"github.com/sqlc-dev/sqlc/internal/engine/postgresql"
	"github.com/sqlc-dev/sqlc/internal/engine/sqlite"
	"github.com/sqlc-dev/sqlc/internal/inflection"
	"github.com/sqlc-dev/sqlc/internal/migrations"
	"github.com/sqlc-dev/sqlc/internal/multierr"
	"github.com/sqlc-dev/sqlc/internal/opts"
	"github.com/sqlc-dev/sqlc/internal/plugin"
	"github.com/sqlc-dev/sqlc/internal/shim"
	"github.com/sqlc-dev/sqlc/internal/sql/ast"
	"github.com/sqlc-dev/sqlc/internal/sql/sqlpath"
)

type (
	Request    = plugin.GenerateRequest
	Catalog    = plugin.Catalog
	Schema     = plugin.Schema
	Table      = plugin.Table
	Enum       = plugin.Enum
	Column     = plugin.Column
	Identifier = plugin.Identifier
	Query      = plugin.Query
	Parameter  = plugin.Parameter
	FileError  = multierr.FileError
)

// Package is one `sql` entry of a configuration, analysed.
type Package struct {
	Name    string
	Engine  string
	Schema  []string
	Queries []string
	Request *Request
	// Statements are the schema's statements in the order sqlc reads them,
	// each as written, with a migration's down section left out: what
	// creates the database the queries are written against.
	Statements []string
}

// Error is every schema or query error of a package, each at its file,
// relative to the configuration's directory.
type Error struct {
	Package string
	Errs    []*FileError
}

func (e *Error) Error() string {
	if len(e.Errs) == 0 {
		return "sqlc: package " + e.Package + " failed"
	}
	f := e.Errs[0]
	return fmt.Sprintf("%s:%d:%d: %s", f.Filename, f.Line, f.Column, f.Err)
}

// Config is a configuration's packages as written, before any is analysed:
// what files each reads.
func Config(r io.Reader) ([]Package, error) {
	conf, err := config.ParseConfig(r)
	if err != nil {
		return nil, err
	}
	if err := config.Validate(&conf); err != nil {
		return nil, err
	}
	var out []Package
	for _, sql := range conf.SQL {
		out = append(out, Package{Name: sql.Name, Engine: string(sql.Engine), Schema: sql.Schema, Queries: sql.Queries})
	}
	return out, nil
}

// Analyze reads the configuration at path and analyses each of its SQL
// packages without a database: a managed or live database analyzer is
// refused.
func Analyze(ctx context.Context, path string) ([]Package, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	conf, err := config.ParseConfig(f)
	f.Close()
	if err != nil {
		return nil, err
	}
	if err := config.Validate(&conf); err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	var out []Package
	for _, sql := range conf.SQL {
		if sql.Database != nil {
			return nil, errors.New("sqlc: a database analyzer needs a database, and analyze reads only files")
		}
		combo := config.Combine(conf, sql)
		abs := sql
		abs.Schema = join(dir, sql.Schema)
		abs.Queries = join(dir, sql.Queries)
		req, err := analyze(ctx, dir, abs, combo)
		if err != nil {
			var me *multierr.Error
			if errors.As(err, &me) {
				e := &Error{Package: sql.Name}
				for _, fe := range me.Errs() {
					rel := *fe
					if r, err := filepath.Rel(dir, fe.Filename); err == nil {
						rel.Filename = r
					}
					e.Errs = append(e.Errs, &rel)
				}
				return nil, e
			}
			return nil, err
		}
		stmts, err := statements(sql.Engine, abs.Schema)
		if err != nil {
			return nil, err
		}
		out = append(out, Package{Name: sql.Name, Engine: string(sql.Engine), Schema: sql.Schema, Queries: sql.Queries, Request: req, Statements: stmts})
	}
	return out, nil
}

func analyze(ctx context.Context, dir string, sql config.SQL, combo config.CombinedSettings) (*Request, error) {
	c, err := compiler.NewCompiler(sql, combo, opts.Parser{})
	if c != nil {
		defer c.Close(ctx)
	}
	if err != nil {
		return nil, err
	}
	if err := c.ParseCatalog(sql.Schema); err != nil {
		return nil, err
	}
	if err := c.ParseQueries(sql.Queries, opts.Parser{}); err != nil {
		return nil, err
	}
	return shim.CodeGenRequest(c.Result(), combo), nil
}

func join(dir string, paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = filepath.Join(dir, p)
	}
	return out
}

type parser interface {
	Parse(io.Reader) ([]ast.Statement, error)
}

func statements(engine config.Engine, schema []string) ([]string, error) {
	var p parser
	switch engine {
	case config.EngineSQLite:
		p = sqlite.NewParser()
	case config.EnginePostgreSQL:
		p = postgresql.NewParser()
	case config.EngineMySQL:
		p = dolphin.NewParser()
	default:
		return nil, nil
	}
	files, err := sqlpath.Glob(schema)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range files {
		blob, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		contents := migrations.RemoveRollbackStatements(string(blob))
		contents = migrations.RemovePsqlMetaCommands(contents)
		stmts, err := p.Parse(strings.NewReader(contents))
		if err != nil {
			return nil, err
		}
		for _, st := range stmts {
			raw := st.Raw
			if raw == nil {
				continue
			}
			end := raw.StmtLocation + raw.StmtLen
			if raw.StmtLen == 0 || end > len(contents) {
				end = len(contents)
			}
			if text := strings.TrimSpace(contents[raw.StmtLocation:end]); text != "" {
				out = append(out, strings.TrimSuffix(text, ";"))
			}
		}
	}
	return out, nil
}

// Singular is name in the singular, as sqlc names a table's model: `authors`
// is `author`.
func Singular(name string) string {
	return inflection.Singular(inflection.SingularParams{Name: name})
}
