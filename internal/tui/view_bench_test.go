package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// BenchmarkView draws one frame of a busy main screen: the sample servers
// and projects, with myapp selected and 500 entries in its log.
func BenchmarkView(b *testing.B) {
	m := sized(newFake(b, sampleConfig()))
	run(m, func() tea.Msg { return startedMsg{} })
	addGolden(m, 0, 500)
	m.sel = rowKey(rowProject, "myapp")
	m.View()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.View()
	}
}
