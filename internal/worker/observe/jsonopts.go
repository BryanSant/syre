package observe

import (
	"encoding/json/v2"

	"github.com/BryanSant/syre/internal/worker/drivers"
)

// unmarshal decodes agent-written JSON (transcripts, session logs) leniently, as
// the chat engines and drivers read the same output: one invalid byte or lone
// surrogate from truncated tool output must not drop a record (drivers.AgentDecodeOpts).
func unmarshal(b []byte, v any) error {
	return json.Unmarshal(b, v, drivers.AgentDecodeOpts)
}
