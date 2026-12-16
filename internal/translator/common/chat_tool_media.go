package common

// InlineChatToolMediaKey asks Chat request translators to keep media on its
// originating tool result. Copilot then emits its own per-image user messages.
type InlineChatToolMediaKey struct{}

// SeparateChatToolMediaKey requests one relay message per tool result, without
// synthetic attribution labels or a merge into the caller's next instruction.
type SeparateChatToolMediaKey struct{}
