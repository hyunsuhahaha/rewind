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

// TCP state transitions feed socket reconstruction: the governor thins every
// other source first and touches them only above TCPProtectLevels.
func TestGovernorThinsTCPStateLast(t *testing.T) {
	p := DefaultPolicy()
	base := p.Normal.TCPStateSampleN
	for level := 0; level <= TCPProtectLevels; level++ {
		k := p.Kernel(p.Normal, level)
		if k.TcpStateSampleN != base {
			t.Errorf("level %d: tcp_state_sample_n = %d, want unchanged %d", level, k.TcpStateSampleN, base)
		}
		if level > 0 && p.Normal.SchedSampleN > 0 && k.SchedSampleN <= p.Normal.SchedSampleN {
			t.Errorf("level %d: sched not coarsened (%d)", level, k.SchedSampleN)
		}
	}
	if got := p.Kernel(p.Normal, TCPProtectLevels+1).TcpStateSampleN; base > 0 && got != base*4 {
		t.Errorf("level %d: tcp_state_sample_n = %d, want %d", TCPProtectLevels+1, got, base*4)
	}
}
