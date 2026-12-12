package harness

import (
	"encoding/json"
	"strings"

	"github.com/mbriggs/fleet/internal/fleet"
)

const scriptFallbackLineCap = 12

type scriptImpl struct{}

func (scriptImpl) Kind() fleet.HarnessKind                 { return fleet.HarnessScript }
func (scriptImpl) BinaryName() string                      { return "sh" }
func (scriptImpl) Capabilities() fleet.HarnessCapabilities { return fleet.HarnessScript.Capabilities() }

func (scriptImpl) BuildHeadless(spec RunSpec) CommandSpec {
	env := map[string]string{
		"FLEET_PROMPT": spec.Prompt,
	}
	if spec.ResumeSessionID != nil {
		env["FLEET_RESUME_SESSION_ID"] = *spec.ResumeSessionID
		env["FLEET_RESUME_PROMPT"] = spec.Prompt
	} else if spec.RuntimeContext != nil {
		env["FLEET_BRIEFING"] = *spec.RuntimeContext
	}
	if spec.Message != nil {
		env["FLEET_MESSAGE"] = *spec.Message
	}

	// Never execute untrusted spec.Prompt as shell code; require standing instructions.
	scriptBody := spec.Instructions
	if strings.TrimSpace(scriptBody) == "" {
		scriptBody = "echo 'fleet script agent has empty instructions' >&2; exit 1"
	}
	interactiveStdin := strings.Contains(scriptBody, "FLEET_APPROVAL_REQUEST")
	args := make([]string, 0, 2+len(spec.ExtraArgs))
	args = append(args, "-c", scriptBody)
	args = append(args, spec.ExtraArgs...)

	return CommandSpec{
		Program:          "/bin/sh",
		Args:             args,
		Env:              env,
		InteractiveStdin: interactiveStdin,
	}
}

func (scriptImpl) BuildInteractiveAttach(_ string) CommandSpec {
	return CommandSpec{
		Program: "/bin/sh",
		Env:     map[string]string{},
	}
}

func (scriptImpl) NewParser(_ PriorUsage) OutputParser {
	return &scriptParser{
		tail: newTailBuffer(scriptFallbackLineCap),
	}
}

func (scriptImpl) FormatApprovalResponse(req ApprovalRequest, decision ApprovalDecision) (string, bool) {
	var payload map[string]string
	if decision.Allow {
		payload = map[string]string{
			"request_id": req.RequestID,
			"decision":   "allow",
		}
	} else {
		payload = map[string]string{
			"request_id": req.RequestID,
			"decision":   "deny",
			"reason":     decision.Reason,
		}
	}
	b, _ := json.Marshal(payload)
	return "FLEET_APPROVAL_RESPONSE=" + string(b) + "\n", true
}

type scriptParser struct {
	tail              tailBuffer
	capturedSessionID bool
}

func (p *scriptParser) ParseLine(line string) ParsedOutput {
	if raw, ok := strings.CutPrefix(line, "FLEET_APPROVAL_REQUEST="); ok {
		var val map[string]json.RawMessage
		if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &val); err == nil && val != nil {
			if reqID, ok := jsonString(val, "request_id"); ok && reqID != "" {
				toolName, ok := jsonString(val, "tool_name")
				if !ok || toolName == "" {
					toolName = "tool"
				}
				toolInput := val["input"]
				if len(toolInput) == 0 {
					toolInput = json.RawMessage(`{}`)
				}
				return ParsedOutput{
					ApprovalRequests: []ApprovalRequest{{
						RequestID: reqID,
						ToolName:  toolName,
						ToolInput: toolInput,
						Summary:   summarizeApproval(toolName, toolInput),
					}},
				}
			}
		}
	}

	if raw, ok := strings.CutPrefix(line, "FLEET_TOOL="); ok {
		var val map[string]json.RawMessage
		if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &val); err == nil && val != nil {
			name, ok := jsonString(val, "name")
			if !ok || name == "" {
				name = "tool"
			}
			var idPtr *string
			if id, ok := jsonString(val, "id"); ok {
				idPtr = &id
			}
			return ParsedOutput{
				Events: []fleet.SessionEventKind{{
					Kind:  fleet.EventTool,
					ID:    idPtr,
					Name:  name,
					Input: clipToolInput(val["input"]),
				}},
			}
		}
	}

	if strings.TrimSpace(line) == "FLEET_COMPACT" {
		return ParsedOutput{
			Events: []fleet.SessionEventKind{{
				Kind:    fleet.EventCompaction,
				Trigger: "auto",
			}},
		}
	}

	if sid, ok := strings.CutPrefix(line, "FLEET_SESSION_ID="); ok {
		var out ParsedOutput
		if !p.capturedSessionID {
			if valid, err := fleet.ValidateNativeSessionID(strings.TrimSpace(sid)); err == nil {
				p.capturedSessionID = true
				out.SessionID = &valid
			}
		}
		return out
	}

	if summary, ok := strings.CutPrefix(line, "FLEET_SUMMARY="); ok {
		trimmed := strings.TrimSpace(summary)
		return ParsedOutput{
			FinalSummary:  &trimmed,
			Events:        []fleet.SessionEventKind{{Kind: fleet.EventResult, Text: trimmed}},
			UsageDelta:    fleet.UsageDelta{Turns: 1},
			TurnCompleted: true,
		}
	}

	p.tail.pushRaw(line)
	return ParsedOutput{
		Events: []fleet.SessionEventKind{{Kind: fleet.EventStdout, Text: line}},
	}
}

func (p *scriptParser) FallbackSummary() *string {
	return p.tail.join()
}
