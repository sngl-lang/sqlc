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

	"github.com/sngl-lang/sqlc/internal/compiler"
	"github.com/sngl-lang/sqlc/internal/config"
	"github.com/sngl-lang/sqlc/internal/inflection"
	"github.com/sngl-lang/sqlc/internal/migrations"
	"github.com/sngl-lang/sqlc/internal/multierr"
	"github.com/sngl-lang/sqlc/internal/opts"
	"github.com/sngl-lang/sqlc/internal/plugin"
	"github.com/sngl-lang/sqlc/internal/shim"
	"github.com/sngl-lang/sqlc/internal/sql/sqlpath"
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
	// SchemaFiles are the schema's files in the order sqlc reads them, each
	// as sqlc reads it: a migration's down section and psql's meta-commands
	// left out. What creates the database the queries are written against.
	SchemaFiles []SchemaFile
}

// SchemaFile is one file of a package's schema.
type SchemaFile struct {
	// Name is the file's path relative to the configuration's directory.
	Name     string
	Contents string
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
		files, err := schemaFiles(dir, abs.Schema)
		if err != nil {
			return nil, err
		}
		out = append(out, Package{Name: sql.Name, Engine: string(sql.Engine), Schema: sql.Schema, Queries: sql.Queries, Request: req, SchemaFiles: files})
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

func schemaFiles(dir string, schema []string) ([]SchemaFile, error) {
	files, err := sqlpath.Glob(schema)
	if err != nil {
		return nil, err
	}
	var out []SchemaFile
	for _, name := range files {
		blob, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		contents := migrations.RemoveRollbackStatements(string(blob))
		contents = migrations.RemovePsqlMetaCommands(contents)
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			rel = name
		}
		out = append(out, SchemaFile{Name: filepath.ToSlash(rel), Contents: contents})
	}
	return out, nil
}

// Singular is name in the singular, as sqlc names a table's model: `authors`
// is `author`.
func Singular(name string) string {
	return inflection.Singular(inflection.SingularParams{Name: name})
}
