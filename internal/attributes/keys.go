// Package attributes defines the canonical neatlogs.* span attribute keys the
// SDK's own wrappers emit, plus a JSON-driven Mapper (see mapper.go) that
// normalizes attributes from any source — OpenTelemetry GenAI semconv (as
// emitted by Google ADK and others), OpenInference, Traceloop — into the same
// neatlogs.* namespace.
//
// The canonical contract for all span kinds lives in attribute-mapping.json,
// shared verbatim with the Python and TypeScript SDKs. The constants here are
// only the subset the Go wrappers write directly; they intentionally match
// target keys in that JSON.
package attributes

import "strings"

// Span classification.
const (
	SpanKind = "neatlogs.span.kind" // value: "llm", "tool", "agent", "embedding", ...
	Input    = "neatlogs.input.value"
	Internal = "neatlogs.internal" // bool: framework-internal span, not user-facing
	Output   = "neatlogs.output.value"
	// TraceOutput is an application-declared final result on a WORKFLOW root.
	// The backend prefers it over child-derived output when both are present.
	TraceOutput = "neatlogs.trace.output"
)

// GenAIOperationName is the OpenTelemetry GenAI semantic-convention attribute
// that OTel-native frameworks (e.g. Google ADK) set to name the operation
// (invoke_agent / generate_content / execute_tool / ...). The mapper reads it to
// classify span kind when no explicit span-kind attribute is present.
const GenAIOperationName = "gen_ai.operation.name"

// ResolveCanonicalSpanKind applies the same explicit-kind precedence used by
// normalization and transport filtering.
func ResolveCanonicalSpanKind(neatlogsKind, openInferenceKind, traceloopKind string) string {
	for _, kind := range []string{neatlogsKind, openInferenceKind, traceloopKind} {
		if value := strings.TrimSpace(kind); value != "" {
			return value
		}
	}
	return ""
}

// LLM attributes emitted by the genai wrapper.
const (
	LLMProvider  = "neatlogs.llm.provider"
	LLMSystem    = "neatlogs.llm.system"
	LLMModelName = "neatlogs.llm.model_name"
	LLMStreaming = "neatlogs.llm.is_streaming"

	LLMTokenPrompt     = "neatlogs.llm.token_count.prompt"
	LLMTokenCompletion = "neatlogs.llm.token_count.completion"
	LLMTokenTotal      = "neatlogs.llm.token_count.total"
	LLMTokenReasoning  = "neatlogs.llm.token_count.reasoning"
	LLMTokenCacheRead  = "neatlogs.llm.token_count.cache_read"

	LLMTemperature          = "neatlogs.llm.temperature"
	LLMTopP                 = "neatlogs.llm.top_p"
	LLMTopK                 = "neatlogs.llm.top_k"
	LLMMaxTokens            = "neatlogs.llm.max_tokens"
	LLMFrequencyPenalty     = "neatlogs.llm.frequency_penalty"
	LLMPresencePenalty      = "neatlogs.llm.presence_penalty"
	LLMInvocationParameters = "neatlogs.llm.invocation_parameters"

	LLMFinishReason = "neatlogs.llm.finish_reason"
	LLMResponseID   = "neatlogs.llm.response_id"
	LLMChoicePrefix = "neatlogs.llm.choices."

	StreamChunkEvent    = "neatlogs.stream.chunk"
	StreamChunkIndex    = "neatlogs.stream.chunk.index"
	StreamChunkSummary  = "neatlogs.stream.chunk.summary"
	StreamChunkCount    = "neatlogs.stream.chunk_count"
	StreamEventsDropped = "neatlogs.stream.events_dropped"
	StreamCancelled     = "neatlogs.stream.cancelled"
)

// Embedding attributes emitted by the genai wrapper.
const (
	EmbeddingModelName  = "neatlogs.embedding.model_name"
	EmbeddingText       = "neatlogs.embedding.text"
	EmbeddingCount      = "neatlogs.embedding.count"
	EmbeddingDimensions = "neatlogs.embedding.dimensions"
)

// Tool attributes.
const (
	ToolName   = "neatlogs.tool.name"
	ToolInput  = "neatlogs.tool.input"
	ToolOutput = "neatlogs.tool.output"
)

// Retriever attributes. Retrieval / semantic-memory operations (vector search,
// RAG, agent memory recall) use span kind "retriever"; there is no separate
// "memory" kind in the canonical mapping.
const (
	RetrieverQuery     = "neatlogs.retriever.query"
	RetrieverTopK      = "neatlogs.retriever.top_k"
	RetrieverDocuments = "neatlogs.retriever.documents"
	DocumentsCount     = "neatlogs.db.documents_count"
)

// KindRetriever is the span-kind value for retrieval / semantic-memory spans.
const KindRetriever = "retriever"

// Workflow and session attributes.
const (
	WorkflowName       = "neatlogs.workflow_name"
	SessionID          = "neatlogs.session.id"
	SessionParentID    = "neatlogs.session.parent_id"
	SessionFeatureName = "neatlogs.session.feature.name"
	SessionEntryPoint  = "neatlogs.session.entry_point"
	Tags               = "neatlogs.tags"
)

// End-user identity. The end user is the user of the CUSTOMER'S application,
// distinct from the operator running the SDK. Stamped on the trace ROOT span
// only (or as an Init resource-attr default); the backend rolls it up to the
// trace and its session.
const (
	EndUserID       = "neatlogs.end_user.id"
	EndUserMetadata = "neatlogs.end_user.metadata"
)

// Indexed-attribute prefixes. Callers expand with an integer index, e.g.
// fmt.Sprintf("%s%d.role", LLMInputMessagePrefix, i).
const (
	LLMInputMessagePrefix  = "neatlogs.llm.input_messages."
	LLMOutputMessagePrefix = "neatlogs.llm.output_messages."
	LLMToolCallPrefix      = "neatlogs.llm.tool_calls."
	LLMToolPrefix          = "neatlogs.llm.tools."
	LLMToolsTruncated      = "neatlogs.llm.tools_truncated_count"
	// LLMInputMessagesTruncated counts the oldest input messages left off the
	// span because the input-history attribute budget was exhausted; the most
	// recent messages are always kept.
	LLMInputMessagesTruncated = "neatlogs.llm.input_messages_truncated_count"
)

// Span-kind values (lowercase normalized forms; full vocabulary in the JSON).
const (
	KindLLM       = "llm"
	KindTool      = "tool"
	KindEmbedding = "embedding"
	KindWorkflow  = "workflow"
	KindAgent     = "agent"
)
