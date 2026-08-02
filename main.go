package main

import (
	goPlugin "github.com/hashicorp/go-plugin"
	log "github.com/sirupsen/logrus"

	"github.com/argoproj/argo-rollouts/metricproviders/plugin/rpc"

	"github.com/argoproj-labs/rollouts-plugin-metric-holmesgpt/internal/plugin"
)

// handshakeConfig must match the one argo-rollouts' controller expects for
// metric provider plugins (metricproviders/plugin/client/client.go). If the
// handshake fails, the controller shows a user-friendly error rather than
// executing an incompatible plugin binary. This is a UX safeguard, not a
// security boundary.
var handshakeConfig = goPlugin.HandshakeConfig{
	ProtocolVersion:  1,
	MagicCookieKey:   "ARGO_ROLLOUTS_RPC_PLUGIN",
	MagicCookieValue: "metricprovider",
}

func main() {
	logCtx := *log.WithFields(log.Fields{"plugin": plugin.ProviderType})

	rpcPluginImp := &plugin.RpcPlugin{
		LogCtx: logCtx,
	}

	var pluginMap = map[string]goPlugin.Plugin{
		"RpcMetricProviderPlugin": &rpc.RpcMetricProviderPlugin{Impl: rpcPluginImp},
	}

	goPlugin.Serve(&goPlugin.ServeConfig{
		HandshakeConfig: handshakeConfig,
		Plugins:         pluginMap,
	})
}
