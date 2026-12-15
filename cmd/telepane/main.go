// Command telepane opens tmux panes that run on other machines as if they were
// local.
package main

import (
	"os"

	"github.com/danhper/telepane/internal/cli"
)

func main() {
	os.Exit(cli.Execute())
}
