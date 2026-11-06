// Command ego scores OpenTelemetry agent traces against a golden eval set, without re-executing the agent. See
// README.md and docs/STATUS.md for what is supported.
package main

import "github.com/triageagent-dev/ego/egocmd"

func main() { egocmd.Main(nil) }
