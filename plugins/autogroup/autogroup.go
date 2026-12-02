// Package autogroup adds 动态路由组 (dynamic routing groups): pick several
// existing routing groups and compose them into one ordered parent group.
// magpie already routes a group's members one at a time and moves on when one
// fails; with `group/<id>` members (nested groups) that move-on happens across
// groups too. This plugin's page lists the user's routing groups, lets them be
// picked and ordered, saves the parent group group/magpie-auto-group-loop, and
// draws the live route as a DAG (parent → sub-group → model).
//
// It is the window part of the plugin: the page is a part in the window's
// "page" slot (Client, drawn by internal/gui/assets/plugins/autogroup/), and the
// page talks to the app's own /api/groups and /api/gateway/trace, so it needs
// no core change to the page permission list.
package autogroup

import (
	"github.com/yetone/magpie/internal/pluginrt"
)

func init() {
	pluginrt.Register(pluginrt.Manifest{
		ID:       "autogroup",
		API:      "^1",
		Requires: []string{"window", "providers"},
		Name:     "Dynamic routing groups",
		Sub:      "Compose existing routing groups into one ordered parent group that fails over group by group",
		One:      "1 dynamic group",
		Many:     "{n} dynamic groups",
		Parts:    []pluginrt.Part{{Slot: "nav.page", Key: "autogroup"}},
		Client:   []string{"client.js"},
	})
}