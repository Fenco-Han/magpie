package accio

import "encoding/json"

// Accio sends its tools to a model without a parameter schema (the model is
// expected to know them), so a model reached through magpie has to guess:
// it invents argument names, wraps them in "input", and the call fails.
//
// The schemas below are Accio's own, read out of its bundle (the glob, list,
// grep, read, write, edit, skill, present_files, ask_user, sessions_*,
// web_*, task_* and process tools define their parameters there), with the
// prose shortened. They are used only for a tool that arrives with no schema
// of its own; one Accio sends always wins.
//
// These must match the app exactly. A guessed parameter is a validation
// failure when the call arrives, and the app's circuit breaker ends a task
// after three: sessions_spawn takes subagent_type and prompt, not agent_id
// and task, and present_files takes objects, not strings.

var builtinSchemas = map[string]map[string]any{
	"read": schema(`{
		"file_path": {"type": "string", "description": "The file to read: a local path, a file:// URL, or an HTTP/HTTPS URL"},
		"offset": {"type": "integer", "description": "1-based line or record to start at"},
		"limit": {"type": "integer", "description": "How many lines or records to read (default 2000)"},
		"pages": {"type": "string", "description": "Page range for a PDF, such as 1-5"},
		"json_path": {"type": "string", "description": "A subtree of a JSON file to read"},
		"image_prompt": {"type": "string", "description": "A prompt for image analysis"}
	}`, "file_path"),
	"write": schema(`{
		"file_path": {"type": "string", "description": "The file to write"},
		"content": {"type": "string"},
		"append": {"type": "boolean", "description": "Append instead of overwriting"}
	}`, "file_path", "content"),
	"edit": schema(`{
		"file_path": {"type": "string"},
		"old_string": {"type": "string", "description": "The exact text to replace"},
		"new_string": {"type": "string"},
		"replace_all": {"type": "boolean"}
	}`, "file_path", "old_string", "new_string"),
	"list": schema(`{
		"path": {"type": "string", "description": "Absolute path of the directory to list"},
		"ignore": {"type": "array", "items": {"type": "string"}},
		"show_hidden": {"type": "boolean"},
		"sort_by": {"type": "string", "enum": ["name", "modified"]}
	}`),
	"glob": schema(`{
		"pattern": {"type": "string", "description": "The glob pattern, such as **/*.js"},
		"path": {"type": "string", "description": "Absolute path of the directory to search"}
	}`, "pattern"),
	"grep": schema(`{
		"pattern": {"type": "string", "description": "The regular expression to search for"},
		"path": {"type": "string", "description": "File or directory to search"},
		"include": {"type": "string", "description": "A glob pattern to filter files by"},
		"ignore_case": {"type": "boolean"},
		"context_lines": {"type": "integer"}
	}`, "pattern"),
	"bash": schema(`{
		"command": {"type": "string", "description": "The shell command to run"},
		"description": {"type": "string"},
		"workdir": {"type": "string"},
		"timeoutMs": {"type": "number"}
	}`, "command"),
	"skill": schema(`{
		"action": {"type": "string", "description": "install, read, list or search"},
		"skill_id": {"type": "string"},
		"scope": {"type": "string", "enum": ["agent", "plugin", "account"]},
		"target_agent_id": {"type": "string"},
		"plugin_id": {"type": "string"},
		"file": {"type": "string", "description": "File to read within the skill, default SKILL.md"},
		"oss_source": {"type": "object"},
		"enabled": {"type": "boolean"},
		"force": {"type": "boolean"}
	}`, "action"),
	"present_files": schema(`{
		"files": {"type": "array", "minItems": 1, "items": {
			"type": "object",
			"properties": {"path": {"type": "string"}, "label": {"type": "string"}},
			"required": ["path"]
		}}
	}`, "files"),
	"ask_user": schema(`{
		"mode": {"type": "string", "enum": ["form", "chat", "fields", "palette", "sensitive"]},
		"questions": {"type": "array", "items": {"type": "object"}},
		"question": {"type": "string"},
		"placeholder": {"type": "string"},
		"fields": {"type": "array", "items": {"type": "object"}},
		"palettes": {"type": "array", "items": {"type": "object"}},
		"quickReplies": {"type": "array", "items": {"type": "string"}},
		"images": {"type": "array", "items": {"type": "string"}},
		"allowSkip": {"type": "boolean"},
		"consumer_tool": {"type": "string"},
		"storeRef": {"type": "string"},
		"store_ref": {"type": "string"},
		"hostAction": {"type": "object"}
	}`, "mode"),
	// the runtime's own check (gw-session-tools): "task is required" and
	// "agent_id is required"; subagent_type/prompt belong to another
	// variant of the tool and are refused by this one
	"sessions_spawn": schema(`{
		"task": {"type": "string", "description": "The outcome the child is to reach"},
		"agent_id": {"type": "string", "description": "The sub-agent to delegate to"},
		"required_skills": {"type": "array", "items": {"type": "string"}},
		"delivery_mode": {"type": "string", "enum": ["collect_only", "deliverable_owner"]}
	}`, "task", "agent_id"),
	"sessions_send": schema(`{
		"session_key": {"type": "string", "description": "The session key sessions_spawn returned"},
		"message": {"type": "string"}
	}`, "session_key", "message"),
	"web_search": schema(`{
		"query": {"type": "string"},
		"image": {"type": "boolean"},
		"count": {"type": "integer", "minimum": 1, "maximum": 20},
		"country": {"type": "string"},
		"language": {"type": "string"}
	}`, "query"),
	"web_fetch": schema(`{
		"urls": {"type": "array", "minItems": 1, "maxItems": 10, "items": {"type": "string"}},
		"timeout_seconds": {"type": "integer", "minimum": 5, "maximum": 180},
		"batch_size": {"type": "integer", "minimum": 1, "maximum": 5},
		"parallel_batches": {"type": "integer", "minimum": 1, "maximum": 4},
		"retry_count": {"type": "integer", "minimum": 0, "maximum": 4}
	}`, "urls"),
	"get_time": schema(`{}`),
	"task_create": schema(`{
		"subject": {"type": "string"},
		"description": {"type": "string"},
		"activeForm": {"type": "string"},
		"taskListId": {"type": "string"}
	}`, "subject", "description"),
	"task_update": schema(`{
		"taskId": {"type": "string"},
		"status": {"type": "string", "enum": ["pending", "in_progress", "completed", "archived"]},
		"subject": {"type": "string"},
		"description": {"type": "string"},
		"activeForm": {"type": "string"},
		"owner": {"type": "string"},
		"addBlockedBy": {"type": "array", "items": {"type": "string"}},
		"removeBlockedBy": {"type": "array", "items": {"type": "string"}},
		"addBlocks": {"type": "array", "items": {"type": "string"}},
		"removeBlocks": {"type": "array", "items": {"type": "string"}},
		"taskListId": {"type": "string"}
	}`, "taskId"),
	"task_get": schema(`{
		"taskId": {"type": "string"},
		"taskListId": {"type": "string"}
	}`, "taskId"),
	"task_list": schema(`{
		"taskListId": {"type": "string"}
	}`),
	"process": schema(`{
		"action": {"type": "string", "enum": ["list", "poll", "log", "write", "kill", "remove"]},
		"processId": {"type": "string"},
		"offset": {"type": "integer"},
		"limit": {"type": "integer"},
		"input": {"type": "string"}
	}`, "action"),
}

// schema builds an object schema from properties as JSON, with the
// parameters a call can't work without marked required.
func schema(props string, required ...string) map[string]any {
	s := map[string]any{"type": "object"}
	var p map[string]any
	if err := json.Unmarshal([]byte(props), &p); err == nil && len(p) > 0 {
		s["properties"] = p
	}
	if len(required) > 0 {
		r := make([]any, 0, len(required))
		for _, k := range required {
			r = append(r, k)
		}
		s["required"] = r
	}
	return s
}

// fillSchema is the schema for a bare tool, nil when none is known.
func fillSchema(name string) any {
	if s, ok := builtinSchemas[name]; ok {
		return s
	}
	return nil
}
