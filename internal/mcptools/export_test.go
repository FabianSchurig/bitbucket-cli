package mcptools

import (
	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
)

// RecoverToolPanics exposes the panic-recovery wrapper so tests can force a handler panic.
var RecoverToolPanics = recoverToolPanics

// CatalogToolGroup returns the grouped-mode ToolGroup of an embedded catalog
// group with every operation and no overrides.
func CatalogToolGroup(id string) ToolGroup {
	policy := &config.Config{Server: config.ServerConfig{AllowedMethods: []string{"GET", "POST", "PUT", "PATCH", "DELETE"}}}
	for _, g := range catalog.Default().Groups {
		if g.ID == id {
			if ops, err := allowedOperations(g, policy); err == nil && len(ops) > 0 {
				return groupedTool(g, ops, policy).group
			}
		}
	}
	panic("no catalog group " + id)
}
