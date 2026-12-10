// Package all links every built-in accelerator profile into a binary. Main
// packages import it for its side effect; core packages must not.
package all

import (
	_ "github.com/ssk2/node-health/pkg/profile/fake"
	_ "github.com/ssk2/node-health/pkg/profile/nvidia"
)
