// Package bundled embeds the same offline scripts that plugin authors can copy.
package bundled

import "embed"

//go:embed template/sh/*.json template/sh/*.sh examples/counter/*.json examples/counter/*.sh examples/station-status/*.json examples/station-status/*.sh
var Scripts embed.FS

//go:embed airplay/plugin.base.json
var ReceiverDefaults []byte
