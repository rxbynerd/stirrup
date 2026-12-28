package core

import (
	"context"
	"fmt"
	"slices"

	"github.com/rxbynerd/stirrup/harness/internal/provider/quirks"
	"github.com/rxbynerd/stirrup/harness/internal/router"
	"github.com/rxbynerd/stirrup/harness/internal/tool"
	"github.com/rxbynerd/stirrup/types"
)

// maxSearchReferences bounds the tool references kept from one native
// tool_search_result block.
const maxSearchReferences = 256

// maxLoggedSearchReferences and maxLoggedSearchReferenceBytes bound the
// dropped references named in one debug log line, and the length of each:
// they are provider text of any size.
const (
	maxLoggedSearchReferences     = 16
	maxLoggedSearchReferenceBytes = 256
)

// lazySearch is the tool search a turn offers the model under lazy tool
// loading: the provider's native search, or the harness tool_search.
type lazySearch struct {
	native bool
	// tool is the native search tool's name; empty for the harness search.
	tool string
}

// notLoadedMessage is the rejection text for a call to the deferred tool
// name before a search has loaded it.
func (s lazySearch) notLoadedMessage(name string) string {
	if s.native {
		return fmt.Sprintf("Tool %q is not loaded; search for it with %s first", name, s.tool)
	}
	return fmt.Sprintf("Tool %q is not loaded; call %s to load it first", name, types.ToolSearchToolName)
}

// visibleTools returns the tool definitions a turn routed to selection
// sends, and the tool search it offers. Without lazy loading every
// registered tool is sent.
func (l *AgenticLoop) visibleTools(selection router.ModelSelection) ([]types.ToolDefinition, lazySearch) {
	if l.LazyTools == nil {
		return l.Tools.List(), lazySearch{}
	}
	var capability quirks.ToolSearchCapability
	if l.ToolSearch != nil {
		capability = l.ToolSearch(selection.Provider, selection.Model)
	}
	search := lazySearchFor(l.LazyTools, capability)
	return l.LazyTools.Visible(search.native), search
}

// lazySearchFor returns the tool search a turn offers when the routed
// (provider, model) pair has capability.
func lazySearchFor(loader *tool.LazyLoader, capability quirks.ToolSearchCapability) lazySearch {
	if loader.UsesNative(capability.Supported) {
		return lazySearch{native: true, tool: capability.NativeToolName()}
	}
	return lazySearch{}
}

// deferredToolLoaded reports whether a search has loaded the deferred tool
// presented as name.
func (l *AgenticLoop) deferredToolLoaded(name string) bool {
	return l.LazyTools != nil && l.LazyTools.Loaded(l.LazyTools.InternalID(name))
}

// undeferUnreferenced returns toolDefs for a native-search request whose
// history is prepared, with every loaded deferred tool that no search
// result in prepared references sent like an eager tool: without Deferred
// or Namespace. Only a result answering a call to the turn's native search
// tool counts, since the provider drops search blocks from another
// provider's tool. Nothing is un-deferred while prepared ends on an
// unanswered call to that tool, a paused turn's continuation: the search
// tool must stay on the request to answer it. prepared must still carry
// internal IDs. toolDefs is not modified; it is returned as-is when nothing
// changes.
func (l *AgenticLoop) undeferUnreferenced(toolDefs []types.ToolDefinition, search lazySearch, prepared []types.Message) []types.ToolDefinition {
	if l.LazyTools == nil || !search.native || endsOnUnansweredSearch(prepared, search.tool) {
		return toolDefs
	}
	referenced := nativeSearchReferences(prepared, search.tool)
	var out []types.ToolDefinition
	for i, def := range toolDefs {
		if !def.Deferred {
			continue
		}
		id := l.LazyTools.InternalID(def.Name)
		if referenced[id] || !l.LazyTools.Loaded(id) {
			continue
		}
		if out == nil {
			out = slices.Clone(toolDefs)
		}
		out[i].Deferred = false
		out[i].Namespace, out[i].NamespaceDescription = "", ""
	}
	if out == nil {
		return toolDefs
	}
	return out
}

// endsOnUnansweredSearch reports whether the last message holds a
// tool_search call named searchTool that no tool_search_result in that
// message answers.
func endsOnUnansweredSearch(messages []types.Message, searchTool string) bool {
	if len(messages) == 0 {
		return false
	}
	content := messages[len(messages)-1].Content
	answered := make(map[string]bool)
	for _, b := range content {
		if b.Type == "tool_search_result" {
			answered[b.ToolUseID] = true
		}
	}
	return slices.ContainsFunc(content, func(b types.ContentBlock) bool {
		return b.Type == "tool_search" && b.Name == searchTool && !answered[b.ID]
	})
}

// nativeSearchReferences returns the names referenced by the successful
// tool_search_result blocks in messages that answer, in the same message,
// a tool_search call named searchTool. Its result must contain every
// (call, result) pair the Responses adapter rebuilds into a
// tool_search_output, so an un-deferred tool never appears inside one.
func nativeSearchReferences(messages []types.Message, searchTool string) map[string]bool {
	referenced := make(map[string]bool)
	for _, m := range messages {
		calls := make(map[string]bool)
		for _, b := range m.Content {
			if b.Type == "tool_search" && b.ID != "" && b.Name == searchTool {
				calls[b.ID] = true
			}
		}
		for _, b := range m.Content {
			if b.Type != "tool_search_result" || b.IsError || !calls[b.ToolUseID] {
				continue
			}
			for _, id := range b.ToolReferences {
				referenced[id] = true
			}
		}
	}
	return referenced
}

// presentToolReferences returns messages with tool_search_result
// references under the names the provider knows the tools by.
func (l *AgenticLoop) presentToolReferences(messages []types.Message) []types.Message {
	if l.LazyTools == nil {
		return messages
	}
	return l.LazyTools.PresentReferences(messages)
}

// loadSearchedTools rewrites the references of every tool_search_result
// block in a response, in place, to the form searchReferences stores, and
// loads the deferred tools among them. paused holds the blocks of
// the paused turn a continuation extends, whose calls the continuation's
// results may answer. offered is the search the turn offered; unless it is
// the provider's native one, a result is unsolicited, keeps no references
// and loads nothing. Each search that loaded a tool not already loaded is
// reported as a tools_loaded event; the tools it loaded are returned in
// order.
func (l *AgenticLoop) loadSearchedTools(ctx context.Context, blocks, paused []types.ContentBlock, offered lazySearch) []string {
	searches := map[string]types.ContentBlock{}
	for _, b := range paused {
		if b.Type == "tool_search" {
			searches[b.ID] = b
		}
	}
	var loaded []string
	for i := range blocks {
		b := &blocks[i]
		switch b.Type {
		case "tool_search":
			searches[b.ID] = *b
		case "tool_search_result":
			b.ToolReferences = l.searchReferences(ctx, b.ToolReferences, offered)
			if b.IsError || len(b.ToolReferences) == 0 {
				continue
			}
			added := l.LazyTools.Load(b.ToolReferences)
			if len(added) == 0 {
				continue
			}
			search := searches[b.ToolUseID]
			l.emitToolsLoaded(types.ToolsLoadedSourceNative, search.Name, search.Input, added)
			loaded = append(loaded, added...)
		}
	}
	return loaded
}

// searchReferences returns refs as the history stores them: in order, each
// tool the request sent, deferred or eager, under its internal ID, and the
// native search tool verbatim. Signed thinking after the result is bound to
// its exact content, so these are all kept, up to maxSearchReferences. Any
// other name is unvetted provider text that fails every later request
// carrying it, so it is dropped, as every reference is when the turn did
// not offer the native search. Drops are logged at debug.
func (l *AgenticLoop) searchReferences(ctx context.Context, refs []string, offered lazySearch) []string {
	if len(refs) == 0 {
		return nil
	}
	var kept, dropped []string
	droppedCount := 0
	for _, name := range refs {
		if id, ok := l.sentReference(name, offered); ok && len(kept) < maxSearchReferences {
			kept = append(kept, id)
			continue
		}
		droppedCount++
		if len(dropped) < maxLoggedSearchReferences {
			logged, _ := truncateBytes(name, maxLoggedSearchReferenceBytes)
			dropped = append(dropped, logged)
		}
	}
	if droppedCount > 0 {
		l.Logger.DebugContext(ctx, "tool search result references dropped",
			"nativeSearch", offered.native, "dropped", droppedCount, "tools", dropped)
	}
	return kept
}

// sentReference returns the stored form of a reference to name, and
// whether the request that offered the search sent a tool of that name.
func (l *AgenticLoop) sentReference(name string, offered lazySearch) (string, bool) {
	switch {
	case !offered.native:
		return "", false
	case name == offered.tool:
		return name, true
	}
	return l.LazyTools.NativeSentID(name)
}

// lazyLoadedCount returns how many tools the run has loaded; zero without
// lazy loading.
func (l *AgenticLoop) lazyLoadedCount() int {
	if l.LazyTools == nil {
		return 0
	}
	return l.LazyTools.LoadedCount()
}

// lazyLoadedSince returns the tools loaded after lazyLoadedCount returned
// n.
func (l *AgenticLoop) lazyLoadedSince(n int) []string {
	if l.LazyTools == nil {
		return nil
	}
	return l.LazyTools.LoadedSince(n)
}

// startLazyTools prepares lazy loading for a run: a run that does not
// continue carried history starts with nothing loaded. The loop's first
// run also logs what lazy loading defers and reports every eager name
// that matches no registered tool as a setup warning.
func (l *AgenticLoop) startLazyTools(ctx context.Context, continuesHistory bool) {
	if l.LazyTools == nil {
		return
	}
	if !continuesHistory {
		l.LazyTools.Reset()
	}
	if l.lazyStartReported {
		return
	}
	l.lazyStartReported = true

	counts := l.LazyTools.DeferredCounts()
	msg := "lazy tool loading enabled"
	if counts.Total() == 0 {
		msg = "lazy tool loading enabled with nothing to defer; every tool is sent"
	}
	l.Logger.InfoContext(ctx, msg,
		"strategy", l.LazyTools.Strategy(),
		"eager", l.LazyTools.EagerCount(),
		"deferred", counts.Total(),
		"deferred.builtIn", counts.BuiltIn,
		"deferred.mcp", counts.MCP,
		"deferred.controlPlane", counts.ControlPlane,
	)
	for _, name := range l.LazyTools.UnknownEager() {
		l.Logger.WarnContext(ctx, "tools.lazyLoading.eager names a tool this run does not have; it is ignored", "tool", name)
		l.emitRunWarning(types.HarnessEvent{
			Message: fmt.Sprintf("tools.lazyLoading.eager names %q, which is not a registered tool; it is ignored", name),
		})
	}
}
