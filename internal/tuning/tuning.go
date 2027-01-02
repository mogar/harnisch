// Package tuning holds the settings that decide how the harness spends the model's context window, in
// one place, so they can be tuned together. Each setting says what it does, what moving it changes,
// and what to watch for.
//
// How the window is managed, in order:
//
//  1. Every tool result is capped (ResultShare, MinResultBytes, MaxResultBytes), and edits return only
//     the changed lines (EditContext).
//  2. Before each request, if it would fill TrimAt percent of the window, the output of older tool
//     calls is replaced with TrimmedResult until the request is under TrimTo percent. The latest
//     KeepRecentSteps steps are never trimmed.
//  3. If trimming can't get under TrimAt, or the model keeps re-running calls whose output was trimmed
//     (TrimmedRepeatsToCompact), the earlier conversation is summarized by the model (compaction) and
//     only the latest messages (KeepRecentPct) are kept.
//
// Symptoms, and what to try:
//
//   - The model reads files, they get trimmed, and it reads them again (a read loop): lower ResultShare
//     so each read costs less of the window, raise KeepRecentSteps so the files it is working from stay
//     in view, or lower TrimmedRepeatsToCompact so the harness summarizes sooner instead of trimming.
//   - Trimming or compaction happens too often: lower TrimTo, so each trim frees more room, or lower
//     ResultShare.
//   - The model forgets what it was doing after a compaction: raise KeepRecentPct, or SummaryShareMax for
//     a longer summary. Both leave less room for new work afterwards. The summary prompt itself is in
//     internal/agent/compact.go.
//   - Requests are refused as too big, or Ollama silently drops the start of the conversation: the
//     token estimate runs low; lower DefaultBytesPerToken (it only matters until the first response is
//     measured).
//
// Percentages are of the most a request may hold (the provider's MaxInputTokens; for Ollama that is
// -num-ctx minus -num-predict).
package tuning

// Tool results.
const (
	// ResultShare: a tool result may fill at most 1/ResultShare of the window (so 10 is a tenth).
	// Raising it makes each result smaller: reads page through files in smaller pieces and bash output
	// is cut sooner, so the model makes more calls, but more results fit at once before trimming. With
	// the Ollama defaults (24.6k tokens) a tenth is about 10 KB, roughly 3k tokens.
	ResultShare = 10
	// ResultBytesPerToken converts ResultShare's tokens to bytes. It needn't be exact.
	ResultBytesPerToken = 4
	// MinResultBytes is the smallest cap, so a small window still leaves the tools usable.
	MinResultBytes = 4 * 1024
	// MaxResultBytes is the largest cap, whatever the window; it also bounds cost on large windows.
	MaxResultBytes = 32 * 1024
	// EditContext is how many unchanged lines an edit's result shows on each side of a change. Those
	// lines count as read, so the model can go on editing near the change without re-reading the file.
	EditContext = 5
)

// Instructions files (AGENTS.md), which go in the system prompt and so are in every request.
const (
	// InstructionsShare: each instructions file may fill at most 1/InstructionsShare of the window; the
	// rest of a longer file is left out, with a note. Lowering it allows longer files at the cost of room
	// for the conversation, on every request. With the Ollama defaults a tenth is about 10 KB.
	InstructionsShare = 10
	// MinInstructionBytes and MaxInstructionBytes bound the cap, as for tool results.
	MinInstructionBytes = 4 * 1024
	MaxInstructionBytes = 32 * 1024
)

// Trimming old tool output. It costs no model call, but the model loses what it hasn't restated.
const (
	// TrimAt is the percentage of the window a request must reach before old tool output is trimmed.
	// Lower values trim earlier and more often; each trim costs one prompt cache miss.
	TrimAt = 70
	// TrimTo is the percentage trimming brings the request down to, in one step. The gap between TrimAt
	// and TrimTo is how much new work fits before the next trim: a wider gap trims less often but
	// removes more each time.
	TrimTo = 40
	// KeepRecentSteps is how many of the latest steps (a model response and its tool results) are never
	// trimmed, since the model is most likely still working from them. Raise it if the model needs
	// several files in view at once; if those steps alone fill the window, compaction takes over.
	KeepRecentSteps = 3
	// MinTrimBytes: results smaller than this are never trimmed. Trimming them saves little, and errors
	// and short confirmations are usually this small.
	MinTrimBytes = 256
	// MaxInputString: a trimmed call's string inputs longer than this (e.g. a file's contents passed to
	// create_file) are shortened too.
	MaxInputString = 256
	// TrimmedResult replaces trimmed output. The model reads it, so its wording matters: inviting the
	// model to simply call the tool again encourages read loops.
	TrimmedResult = "[this output was removed to save room in the context window. Rely on what you " +
		"already concluded from it; call the tool again only if you need specific details from it, " +
		"and then for just the part you need]"
)

// Compaction: the model summarizes the earlier conversation, which the summary replaces. It costs a
// model call, but keeps what was learned in a compact form.
const (
	// TrimmedRepeatsToCompact: once the model has re-run this many calls whose output had been trimmed
	// (the same tool with the same input), the harness compacts instead of trimming again, since
	// trimming is just being undone. Lower it to break read loops sooner; 0 turns the check off.
	TrimmedRepeatsToCompact = 2
	// KeepRecentPct is the share of the window, in percent, that a compaction keeps word for word: the
	// latest messages, and always at least the latest step. More keeps more detail but leaves less room
	// before the next trim or compaction.
	KeepRecentPct = 20
	// CompactWorthPct: an automatic compaction runs only if it would summarize at least this share of
	// the window. It keeps the harness from summarizing a summary over and over when the latest
	// messages alone are large. /compact ignores it.
	CompactWorthPct = 25
	// SummaryInputPct is the share of the window the transcript sent to be summarized may fill; tool
	// output in it is shortened to fit. The rest is room for the instructions.
	SummaryInputPct = 80
	// SummaryShareMax is the share of the window, in percent, that the summary is asked to stay under,
	// up to SummaryWordsMax words.
	SummaryShareMax = 10
	SummaryWordsMax = 3000
)

// Estimating the size of a request.
const (
	// DefaultBytesPerToken converts a request's bytes to tokens until the provider has reported a
	// request's real size; after that the measured rate is used. Code and JSON run at about 3-4 bytes
	// per token; the low end overestimates rather than under.
	DefaultBytesPerToken = 3.0
)

// MCP servers' tool definitions and instructions, which are in every request like the built-in tools'.
const (
	// MCPMaxTools is the most tools one server may offer; a server with more isn't used.
	MCPMaxTools = 64
	// MCPDefinitionBytes is the largest definition (description and input schema) a tool may have. A
	// larger tool is left out rather than cut, since the user reviews exactly what the model gets.
	MCPDefinitionBytes = 16 * 1024
	// MCPInstructionBytes is the same for a server's instructions.
	MCPInstructionBytes = 8 * 1024
	// MCPWarnPct: the user is warned at startup when MCP servers' definitions and instructions fill more
	// than this percentage of the window. It changes nothing else; a larger window, or fewer tools
	// approved in -mcp-review, is what helps.
	MCPWarnPct = 15
)
