// Package bundled contains the same offline example that plugin authors can copy.
package bundled

import _ "embed"

//go:embed template/sh/plugin.json
var HelloManifest string

//go:embed template/sh/hello.sh
var HelloScript string
