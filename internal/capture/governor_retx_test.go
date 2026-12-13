package capture

import "testing"

func TestGovernorThinsRetransmitEvents(t *testing.T) {
	p := DefaultPolicy()
	for level, want := range map[int]uint32{0: 1, 1: 4, 3: 64} {
		if got := p.Kernel(p.Normal, level).TcpRetxSampleN; got != want {
			t.Errorf("level %d: tcp_retx_sample_n = %d, want %d", level, got, want)
		}
	}
}
