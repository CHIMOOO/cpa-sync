// Package cpasync embeds the installer, which the master also serves so an
// intranet server that cannot reach GitHub can install from it.
package cpasync

import _ "embed"

//go:embed install.sh
var Installer []byte
