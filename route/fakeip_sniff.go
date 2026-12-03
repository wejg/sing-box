package route

import (
	"context"
	"strings"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	R "github.com/sagernet/sing-box/route/rule"
	M "github.com/sagernet/sing/common/metadata"
)

func (r *Router) overrideFakeIPDestination(ctx context.Context, metadata *adapter.InboundContext, action *R.RuleActionSniff, sameDestination bool) {
	if !action.OverrideFakeIPDestination || action.OverrideDestination || !metadata.FakeIP || metadata.InboundType != C.TypeTun || !sameDestination || !metadata.Destination.IsDomain() || !metadata.OriginDestination.IsIP() {
		return
	}
	if strings.EqualFold(strings.TrimSuffix(metadata.Destination.Fqdn, "."), strings.TrimSuffix(metadata.Domain, ".")) {
		return
	}
	override := *action
	override.OverrideDestination = true
	if !override.ShouldOverrideDestination(metadata.Domain) {
		return
	}
	r.logger.InfoContext(log.ContextWithOverrideLevel(ctx, log.LevelInfo), "[diag] event=fakeip_sniff_override network=", metadata.Network,
		" fake_ip=", metadata.OriginDestination, " mapped_destination=", metadata.Destination, " sniffed_domain=", metadata.Domain)
	metadata.Destination = M.Socksaddr{Fqdn: metadata.Domain, Port: metadata.Destination.Port}
	metadata.DestinationAddresses = nil
}
