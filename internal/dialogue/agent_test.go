package dialogue

import "testing"

func TestCommitAgentRecordsOwnerOfTheHistory(t *testing.T) {
	s := New(DefaultConfig())
	_, ticket := s.Begin(t.Context())
	if !s.CommitAgent(t.Context(), ticket, "llm", "jarvis", "вопрос", "ответ", false) {
		t.Fatal("agent turn not committed")
	}
	if got := s.View(t.Context()); got.Route != "llm" || got.Agent != "jarvis" || len(got.Messages) != 2 {
		t.Fatalf("snapshot: %+v", got)
	}
	s.Reset(t.Context())
	_, ticket = s.Begin(t.Context())
	s.Commit(t.Context(), ticket, "вопрос", "ответ", false)
	if got := s.View(t.Context()); got.Agent != "" {
		t.Fatalf("main LLM history reports an agent: %+v", got)
	}
}
