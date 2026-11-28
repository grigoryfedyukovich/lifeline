package frontend

import (
	"testing"

	"github.com/gfedyukovich/lifeline/internal/config"
	"github.com/gfedyukovich/lifeline/internal/engine"
)

func TestJoinGuardedByNonNilQueue(t *testing.T) {
	const start = `
	wg.Add(1)
	go func() { defer wg.Done(); for range jobs {} }()
`
	tests := []struct {
		name string
		body string
		warn bool
	}{
		{"conditional pool", "var jobs chan int; if flag { jobs = make(chan int);" + start +
			"}; if jobs != nil { close(jobs); wg.Wait() }", false},
		{"nil guard with else", "jobs := (make(chan int));" + start +
			"if nil == jobs { return } else { close(jobs); wg.Wait() }", false},
		{"zero declaration and make in same block", "var jobs chan int; jobs = make(chan int);" + start +
			"if jobs != nil { close(jobs); wg.Wait() }", false},
		{"early return", "jobs := make(chan int);" + start +
			"if flag { return }; if jobs != nil { close(jobs); wg.Wait() }", true},
		{"make does not dominate start", "var jobs chan int; if flag { jobs = make(chan int) };" + start +
			"if jobs != nil { close(jobs); wg.Wait() }", true},
		{"make precedes only one start", "var jobs chan int; if flag { jobs = make(chan int);" +
			start + "} else {" + start + "}; if jobs != nil { close(jobs); wg.Wait() }", true},
		{"make follows start", "var jobs chan int;" + start +
			"if jobs != nil { close(jobs); wg.Wait(); return }; jobs = make(chan int); _ = jobs", true},
		{"queue reset", "jobs := make(chan int);" + start +
			"if flag { jobs = nil }; if jobs != nil { close(jobs); wg.Wait() }", true},
		{"reset through pointer", "jobs := make(chan int);" + start +
			"p := &jobs; if flag { *p = nil }; if jobs != nil { close(jobs); wg.Wait() }", true},
		{"reset in invoked closure", "jobs := make(chan int);" + start +
			"func(){ if flag { jobs = nil } }(); if jobs != nil { close(jobs); wg.Wait() }", true},
		{"reset by range", "jobs := make(chan int);" + start +
			"for _, jobs = range []chan int{nil} {}; if jobs != nil { close(jobs); wg.Wait() }", true},
		{"zero declaration reentered", "again: var jobs chan int; if flag { jobs = make(chan int);" + start +
			"flag = false; goto again }; if jobs != nil { close(jobs); wg.Wait() }", true},
		{"shadowed make", "make := func(chan int) chan int { return nil }; jobs := make(nil);" + start +
			"if jobs != nil { close(jobs); wg.Wait() }", true},
		{"other queue guard", "jobs := make(chan int); var other chan int;" + start +
			"if other != nil { close(jobs); wg.Wait() }", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := "package p\nimport \"sync\"\nfunc Start(flag bool) { var wg sync.WaitGroup; " + tt.body + " }"
			program := buildProgramFor(t, source, nil)
			diags := engine.Analyze(program, config.Default())
			warn := false
			for _, d := range diags {
				if d.RuleID == "LL1003" {
					warn = true
				}
			}
			if warn != tt.warn {
				t.Fatalf("LL1003 present = %t, want %t; diagnostics: %#v", warn, tt.warn, diags)
			}
		})
	}
}
