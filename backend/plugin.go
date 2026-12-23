// Package main implements the com.paca.gitea backend WASM plugin: the Gitea and
// Forgejo provider of Paca's Git provider SPI. Core drives it through the
// internal-only POST /_git/:op routes; the plugin has no routes of its own, no
// per-project data and no frontend. Connections are access tokens kept encrypted
// here.
package main

import (
	plugin "github.com/Paca-AI/plugin-sdk-go"
	"github.com/Paca-AI/plugin-sdk-go/gitprovider/serve"
)

// giteaPlugin implements plugin.Plugin.
type giteaPlugin struct {
	db  *plugin.DB
	log *plugin.Logger
	cfg *plugin.Config
}

// Init mounts the provider operations.
func (p *giteaPlugin) Init(ctx *plugin.Context) error {
	p.db = ctx.DB()
	p.log = ctx.Log()
	p.cfg = ctx.Config()
	prov := newProvider(newDBStore(p))
	prov.warn = p.log.Warn
	serve.Register(ctx, prov)
	return nil
}

// Shutdown is a no-op for this plugin.
func (p *giteaPlugin) Shutdown() {}
