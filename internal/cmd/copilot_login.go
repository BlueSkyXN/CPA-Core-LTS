package cmd

import "fmt"

// PrintCopilotLoginInstructions directs CLI users to the installed Copilot plugin.
func PrintCopilotLoginInstructions() {
	fmt.Println("To start Copilot device login, open GitHub Copilot in the Panel OAuth page or call GET /v8/management/oauth/auth-url?provider=copilot with your management key.")
}
