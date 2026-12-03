package proxyprobe

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestListenerInventoryRequiresOwnedSocketAndCorrectProtocolState(t *testing.T) {
	loopback := fmt.Sprintf("%08X", binary.NativeEndian.Uint32([]byte{127, 0, 0, 1}))
	table := fmt.Sprintf(`sl local_address rem_address st tx_queue rx tr retr uid timeout inode
0: %s:4A39 00000000:0000 07 0 0 0 0 0 100
1: %s:4A3A 00000000:0000 07 0 0 0 0 0 200
2: %s:4A3B 00000000:0000 0A 0 0 0 0 0 100
`, loopback, loopback, loopback)
	for _, test := range []struct {
		state string
		want  []int
	}{
		{"07", []int{19002, 19003}},
		{"0A", []int{19001, 19002}},
	} {
		missing, err := missingOwnedLoopbackPorts(strings.NewReader(table), map[string]bool{"100": true}, []int{19001, 19002, 19003}, test.state)
		if err != nil || !slices.Equal(missing, test.want) {
			t.Fatalf("state %s missing = %v, %v, want %v", test.state, missing, err, test.want)
		}
	}
}
