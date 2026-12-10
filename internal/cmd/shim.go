package cmd

import (
	"github.com/sngl-lang/sqlc/internal/compiler"
	"github.com/sngl-lang/sqlc/internal/config"
	"github.com/sngl-lang/sqlc/internal/plugin"
	"github.com/sngl-lang/sqlc/internal/shim"
)

func codeGenRequest(r *compiler.Result, settings config.CombinedSettings) *plugin.GenerateRequest {
	return shim.CodeGenRequest(r, settings)
}
