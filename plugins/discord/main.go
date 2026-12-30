// The Discord plugin: slash commands and buttons to check on apps, redeploy them or roll them back. Discord calls the
// Hub over HTTPS for each one and the Hub hands it on, so no connection to Discord is kept open.
package main

import "github.com/asdl/hub/internal/pluginsdk"

func main() {
	pluginsdk.Run(func(hub *pluginsdk.Hub) pluginsdk.Plugin { return newBot(hub) })
}
