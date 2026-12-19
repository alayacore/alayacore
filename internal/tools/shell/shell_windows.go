//go:build windows

package shell

import "os/exec"

// powershellBuildCmd is the shared command builder for PowerShell-based shells.
func powershellBuildCmd(binary, command string) *exec.Cmd {
	return exec.Command(binary, "-NoLogo", "-NonInteractive", "-Command", command)
}

// cmdBuildCmd is the command builder for cmd.exe.
func cmdBuildCmd(binary, command string) *exec.Cmd {
	return exec.Command(binary, "/C", command)
}

// ----- Windows shell definitions -----

var (
	shellPwsh = &Shell{
		Name:           "PowerShell Core",
		Binary:         "pwsh",
		PromptFragment: "Execute a command using PowerShell (pwsh). Commands already start in the current working directory. Use the workdir argument to run in another directory; do not prepend cd. Commands run non-interactively: stdin is NUL and there is no console, so programs expecting user input get EOF or an error at once instead of waiting.",
		BuildCmd:       powershellBuildCmd,
	}

	shellPowerShell = &Shell{
		Name:           "Windows PowerShell",
		Binary:         "powershell",
		PromptFragment: "Execute a command using Windows PowerShell. Commands already start in the current working directory. Use the workdir argument to run in another directory; do not prepend cd. Commands run non-interactively: stdin is NUL and there is no console, so programs expecting user input get EOF or an error at once instead of waiting.",
		BuildCmd:       powershellBuildCmd,
	}

	shellCmd = &Shell{
		Name:           "cmd",
		Binary:         "cmd",
		PromptFragment: "Execute a command using cmd.exe. Commands already start in the current working directory. Use the workdir argument to run in another directory; do not prepend cd. No PowerShell cmdlets. Commands run non-interactively: stdin is NUL and there is no console, so programs expecting user input get EOF or an error at once instead of waiting.",
		BuildCmd:       cmdBuildCmd,
	}
)

// knownShells lists shells in preference order for Windows.
// cmd.exe is always available on Windows, so the list is guaranteed to
// produce a match.
var knownShells = []*Shell{
	shellPwsh,
	shellPowerShell,
	shellCmd,
}
