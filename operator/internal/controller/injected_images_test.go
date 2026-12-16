package controller

import "testing"

// SetInjectedImages is how the operator chart re-points the two references the
// manager names for the pods it creates. Its contract matters on both sides:
// a non-empty argument replaces the build-time default (offline installs), and
// an empty one leaves it alone (online installs, local builds, the e2e) — the
// chart renders no flag in that case, so an empty string must not blank the
// reference.
func TestSetInjectedImages(t *testing.T) {
	origAgent, origInit := activityAgentImage, permissionInitImage
	t.Cleanup(func() { activityAgentImage, permissionInitImage = origAgent, origInit })

	const (
		agentRef = "registry.example:5000/suanova/cubestack-activity-agent:v2.1.0"
		initRef  = "registry.example:5000/mirrors/docker.io/library/busybox:1.38.0"
	)

	t.Run("both overridden", func(t *testing.T) {
		activityAgentImage, permissionInitImage = origAgent, origInit
		SetInjectedImages(agentRef, initRef)
		if activityAgentImage != agentRef {
			t.Errorf("activityAgentImage = %q, want %q", activityAgentImage, agentRef)
		}
		if permissionInitImage != initRef {
			t.Errorf("permissionInitImage = %q, want %q", permissionInitImage, initRef)
		}
	})

	t.Run("empty arguments keep the defaults", func(t *testing.T) {
		activityAgentImage, permissionInitImage = origAgent, origInit
		SetInjectedImages("", "")
		if activityAgentImage != origAgent {
			t.Errorf("activityAgentImage = %q, want the default %q", activityAgentImage, origAgent)
		}
		if permissionInitImage != origInit {
			t.Errorf("permissionInitImage = %q, want the default %q", permissionInitImage, origInit)
		}
	})

	t.Run("one at a time", func(t *testing.T) {
		activityAgentImage, permissionInitImage = origAgent, origInit
		SetInjectedImages(agentRef, "")
		if activityAgentImage != agentRef {
			t.Errorf("activityAgentImage = %q, want %q", activityAgentImage, agentRef)
		}
		if permissionInitImage != origInit {
			t.Errorf("permissionInitImage = %q, want the default", permissionInitImage)
		}

		activityAgentImage = origAgent
		SetInjectedImages("", initRef)
		if permissionInitImage != initRef {
			t.Errorf("permissionInitImage = %q, want %q", permissionInitImage, initRef)
		}
		if activityAgentImage != origAgent {
			t.Errorf("activityAgentImage = %q, want the default", activityAgentImage)
		}
	})
}

// SetInjectedRouterImage has no compiled-in default: the manager only learns a
// router image when the platform chart renders the flag, and a chart that
// renders none must leave the CPU router role resolving the way it always did
// (inheriting the engine build image). So an empty argument must not touch the
// current value and the zero value stays empty.
func TestSetInjectedRouterImage(t *testing.T) {
	orig := routerImage
	t.Cleanup(func() { routerImage = orig })

	const routerRef = "registry.example:5000/mirrors/docker.io/lmsysorg/sgl-router:v0.1.0"

	t.Run("default is empty", func(t *testing.T) {
		routerImage = ""
		SetInjectedRouterImage("")
		if routerImage != "" {
			t.Errorf("routerImage = %q, want empty", routerImage)
		}
	})

	t.Run("non-empty overrides", func(t *testing.T) {
		routerImage = ""
		SetInjectedRouterImage(routerRef)
		if routerImage != routerRef {
			t.Errorf("routerImage = %q, want %q", routerImage, routerRef)
		}
	})

	t.Run("empty keeps the current value", func(t *testing.T) {
		routerImage = routerRef
		SetInjectedRouterImage("")
		if routerImage != routerRef {
			t.Errorf("routerImage = %q, want %q", routerImage, routerRef)
		}
	})
}
