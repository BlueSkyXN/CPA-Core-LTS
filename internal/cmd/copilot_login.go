package cmd

import (
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// DoCopilotLogin explains the LTS credential model. Copilot is provided by the
// Copilot plugin: its device login runs through the Management API
// (/v0/management/copilot/auth-url) or the Panel, so no built-in flow runs here
// and no built-in Copilot credential format is written.
func DoCopilotLogin(cfg *config.Config, opts *LoginOptions) {
	if opts == nil {
		opts = &LoginOptions{}
	}
	fmt.Println("Copilot login is provided by the Copilot plugin: start it from the Panel or POST /v0/management/copilot/auth-url.")
}
