// Package ui serves the run inspector.
//
// Server-rendered shell, embedded assets, and a poll that patches the page in
// place. No build step and no framework: the whole point of the page is to show
// steps accumulating in a store, and anything that needs npm to do that would
// be a second project.
package ui

import (
	"embed"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

//go:embed index.html style.css app.js
var assets embed.FS

// Handler serves the page and its two assets. Everything dynamic arrives
// through the JSON endpoints the agent mounts separately.
func Handler() http.Handler {
	mux := http.NewServeMux()

	page, err := assets.ReadFile("index.html")
	if err != nil {
		// embedded at compile time, so this cannot fail at runtime. a panic
		// here means the build is broken, which is a startup problem.
		panic("ui: " + err.Error())
	}

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})
	// the run page is the same document: the run id is read from the path by
	// the script, so there is one template rather than two.
	mux.HandleFunc("GET /runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})

	// the orders page is the same document again. the script reads the path
	// and decides which section to show, so there is still one template.
	mux.HandleFunc("GET /orders", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})

	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServerFS(assets)))
	return mux
}

// StepOrder sorts step names into the order they ran.
//
// It needs no timestamps, because the names already carry the order: that is
// what makes them replayable at all. ticket is first, then each turn's model
// call, then that turn's tool calls in the order the model asked for them.
//
// A name this does not recognise sorts last, alphabetically, so a new kind of
// step shows up at the bottom instead of disappearing.
func StepOrder(names []string) []string {
	out := append([]string(nil), names...)

	rank := func(name string) (int, int, int) {
		switch {
		case name == "ticket":
			return 0, 0, 0
		case strings.HasPrefix(name, "llm-"):
			return atoi(name[len("llm-"):]), 0, 0
		case strings.HasPrefix(name, "tool-"):
			turn, index, ok := strings.Cut(name[len("tool-"):], "-")
			if !ok {
				break
			}
			return atoi(turn), 1, atoi(index)
		}
		return 1 << 30, 0, 0
	}

	slices.SortFunc(out, func(a, b string) int {
		at, ap, ai := rank(a)
		bt, bp, bi := rank(b)
		switch {
		case at != bt:
			return at - bt
		case ap != bp:
			return ap - bp
		case ai != bi:
			return ai - bi
		}
		return strings.Compare(a, b)
	})
	return out
}

// Kind labels a step for the page: what sort of thing it was.
func Kind(name string) string {
	switch {
	case name == "ticket":
		return "ticket"
	case strings.HasPrefix(name, "llm-"):
		return "model"
	case strings.HasPrefix(name, "tool-"):
		return "tool"
	}
	return "step"
}

func atoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 1 << 29
	}
	return n
}
