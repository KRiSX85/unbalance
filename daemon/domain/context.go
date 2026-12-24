package domain

import (
	"net/netip"

	"github.com/cskr/pubsub"
)

type Context struct {
	Config

	Port    string
	LogsDir string
	DataDir string
	Paths   RuntimePaths
	// SetupCodeFile is where the daemon writes the one-time code that
	// authorizes setting the first password.
	SetupCodeFile string
	// TrustedProxies lists the reverse proxies whose forwarded headers are
	// honored. Empty means none.
	TrustedProxies []netip.Prefix
	Hub            *pubsub.PubSub
}
