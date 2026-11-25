package option

import (
	"encoding/json"
	"testing"
)

func TestHysteria2OutboundPacketReplicationJSON(t *testing.T) {
	var options Hysteria2OutboundOptions
	if err := json.Unmarshal([]byte(`{"server":"example.com","server_port":443,"packet_replication":{"enabled":true,"copies":2}}`), &options); err != nil {
		t.Fatal(err)
	}
	if options.PacketReplication == nil || !options.PacketReplication.Enabled || options.PacketReplication.Copies != 2 {
		t.Fatalf("packet replication=%+v", options.PacketReplication)
	}
}
