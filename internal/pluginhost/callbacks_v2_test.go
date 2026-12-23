package pluginhost

import (
	"context"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
)

func TestV2CallbackParity(t *testing.T) {
	h := &Host{}
	n := 0
	for k, m := range binaryMethods {
		if k.Direction != wire.Host {
			continue
		}
		n++
		in, err := encodeV2(k, wire.Request, m.request())
		if err != nil {
			t.Fatal(err)
		}
		instance := &hostCallbackInstance{}
		instance.closed.Store(true)
		if _, e := h.fromV2(withHostCallbackIdentity(context.Background(), "owner", instance), in); e == nil {
			t.Fatal(k)
		}
	}
	if n != 23 {
		t.Fatal(n)
	}
}

func TestV2CallbackPermissionsMatchLegacy(t *testing.T) {
	h := New()
	t.Cleanup(h.ShutdownAll)
	grantPluginPermissionsForTest(h, "fixture", config.PluginPermissions{})
	ctx := withHostCallbackIdentity(context.Background(), "fixture", &hostCallbackInstance{})
	for _, method := range []string{
		pluginabi.MethodHostModelExecute, pluginabi.MethodHostModelExecuteStream,
		pluginabi.MethodHostModelStreamRead, pluginabi.MethodHostModelStreamClose,
		pluginabi.MethodHostAuthList, pluginabi.MethodHostAuthGet, pluginabi.MethodHostAuthGetRuntime,
		pluginabi.MethodHostAuthSave, pluginabi.MethodHostRoutingResetCooldown,
	} {
		t.Run(method, func(t *testing.T) {
			key, ok := wire.Lookup(wire.Host, method)
			if !ok {
				t.Fatal("missing host method")
			}
			frame, err := encodeV2(key, wire.Request, binaryMethods[key].request())
			if err != nil {
				t.Fatal(err)
			}
			_, legacy := h.callFromPlugin(ctx, method, nil)
			_, binary := h.fromV2(ctx, frame)
			if legacy == nil || !strings.Contains(legacy.Error(), "not allowed") || binary == nil || binary.Error() != legacy.Error() {
				t.Fatalf("permission check diverged: legacy=%v binary=%v", legacy, binary)
			}
		})
	}
}
