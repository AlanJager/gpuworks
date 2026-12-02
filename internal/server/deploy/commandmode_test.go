package deploy

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	cmdPath        = "container_overrides.cmd_display"
	entrypointPath = "container_overrides.entrypoint_display"
)

// A command or entrypoint typed as text is read with the same rules as the
// extra_args text box: quotes group words, a backslash escapes outside single
// quotes, and the quote characters do not reach the argv.
func TestParseCommandDisplayReadsTextLikeTheArgumentsBox(t *testing.T) {
	for name, tc := range map[string]struct {
		text string
		want []string
	}{
		"double quoted value with a space": {
			text: `python -m sglang.launch_server --served-model-name "my model"`,
			want: []string{"python", "-m", "sglang.launch_server", "--served-model-name", "my model"},
		},
		"single quoted JSON": {
			text: `vllm serve /model --chat-template-kwargs '{"a": 1}'`,
			want: []string{"vllm", "serve", "/model", "--chat-template-kwargs", `{"a": 1}`},
		},
		"escaped quotes inside double quotes": {
			text: `serve --chat-template-kwargs "{\"a\": 1}"`,
			want: []string{"serve", "--chat-template-kwargs", `{"a": 1}`},
		},
		"escaped space outside quotes": {
			text: `serve --name my\ model`,
			want: []string{"serve", "--name", "my model"},
		},
		"quoted value after an equals sign": {
			text: `serve --served-model-name="my model" --port=30000`,
			want: []string{"serve", "--served-model-name=my model", "--port=30000"},
		},
		"unicode value": {
			text: `serve --served-model-name "模型 一号"`,
			want: []string{"serve", "--served-model-name", "模型 一号"},
		},
		"unicode whitespace separates words": {
			text: "serve　--port 30000",
			want: []string{"serve", "--port", "30000"},
		},
		"runs of spaces and tabs": {
			text: "  python   -m\tvllm.entrypoints.openai.api_server  \n",
			want: []string{"python", "-m", "vllm.entrypoints.openai.api_server"},
		},
		// The documented backslash rule (docs/explanation/launch-config.md):
		// outside single quotes, double quotes included, a backslash keeps
		// the next character and is dropped; single quotes keep it.
		"backslash inside double quotes is dropped": {
			text: `serve --pattern "^\d+$"`,
			want: []string{"serve", "--pattern", `^d+$`},
		},
		"backslash inside single quotes is kept": {
			text: `serve --pattern '^\d+$'`,
			want: []string{"serve", "--pattern", `^\d+$`},
		},
		"empty quoted argument": {
			text: `serve --suffix ''`,
			want: []string{"serve", "--suffix", ""},
		},
		"JSON argv": {
			text: `["python", "-m", "x y"]`,
			want: []string{"python", "-m", "x y"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ParseCommandDisplay(ParamFieldContainerCmd, tc.text)
			if err != nil {
				t.Fatalf("ParseCommandDisplay(%q) error = %v", tc.text, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ParseCommandDisplay(%q) = %q, want %q", tc.text, got, tc.want)
			}
			// The same text in the extra_args box gives the same words.
			if args, err := ParseArgsText(tc.text); err != nil || !slices.Equal(args, tc.want) {
				t.Fatalf("ParseArgsText(%q) = %q, %v; the two fields must read text alike", tc.text, args, err)
			}
		})
	}
}

// Text the tokenizer cannot read is refused on the field it came from, so
// evaluate puts the error on that control and create refuses the request
// instead of starting an engine with half a value.
func TestParseCommandDisplayRefusesUnreadableTextOnItsField(t *testing.T) {
	for name, tc := range map[string]struct {
		field, path, text string
	}{
		"unterminated double quote in cmd":        {ParamFieldContainerCmd, cmdPath, `serve --served-model-name "my model`},
		"unterminated single quote in entrypoint": {ParamFieldContainerEntrypoint, entrypointPath, `python -c 'print(1)`},
		"trailing escape":                         {ParamFieldContainerCmd, cmdPath, `serve --name \`},
		"empty":                                   {ParamFieldContainerCmd, cmdPath, ""},
		"only spaces":                             {ParamFieldContainerEntrypoint, entrypointPath, "  \t "},
		"empty JSON argv":                         {ParamFieldContainerCmd, cmdPath, "[]"},
		"broken JSON argv":                        {ParamFieldContainerEntrypoint, entrypointPath, `["python",`},
	} {
		t.Run(name, func(t *testing.T) {
			argv, err := ParseCommandDisplay(tc.field, tc.text)
			var paramErr *ParamError
			if !errors.As(err, &paramErr) || paramErr.Key != tc.field {
				t.Fatalf("ParseCommandDisplay(%q) = %q, %v; want a ParamError on %s", tc.text, argv, err, tc.field)
			}
			var product *messages.ProductError
			if !errors.As(err, &product) || product.Code() != messages.ErrorFieldInvalid || product.Params()["field"] != tc.path || product.Params()["detail"] == "" {
				t.Fatalf("ParseCommandDisplay(%q) = %v; want %s naming %s with a detail", tc.text, err, messages.ErrorFieldInvalid, tc.path)
			}
		})
	}
}

// FormatArgsText is the formatter that matches the command text: an argv
// written with it reads back as the same argv. No server path writes command
// text today; this guards the formatter extra_args shares with the command
// fields (evaluate's form values, stored ExtraArgsText), and is the one to
// use if the server ever pre-fills a command box.
func TestCommandDisplayRoundTripsThroughFormatArgsText(t *testing.T) {
	for _, argv := range [][]string{
		{"python", "-m", "sglang.launch_server", "--served-model-name", "my model"},
		{"serve", "--chat-template-kwargs", `{"a": 1}`, `it's`, `back\slash`},
		{"serve", "--suffix", "", "模型 一号", "tab\there"},
	} {
		text := FormatArgsText(argv)
		got, err := ParseCommandDisplay(ParamFieldContainerEntrypoint, text)
		if err != nil || !slices.Equal(got, argv) {
			t.Fatalf("ParseCommandDisplay(FormatArgsText(%q)) = %q, %v via %q", argv, got, err, text)
		}
		if again := FormatArgsText(got); again != text {
			t.Fatalf("display is not stable: %q then %q", text, again)
		}
	}
}

// A manual command is a shell script, not argv text: it never reaches the
// tokenizer, so a quote the tokenizer would call unterminated and a
// backslash it would drop are handed to the shell exactly as written.
func TestManualScriptIsNotReadAsArgvText(t *testing.T) {
	script := `python -c 'print(1)' && grep -E 'a\d+' /tmp/x; echo "it's" \
  --port 30000 --pattern "^\d+$" --open "unterminated`
	params := Params{ModelPath: "/model", APIPort: 30000, AssignedGPUs: 1, TensorParallel: 1, NNodes: 1}
	if _, err := ParseCommandDisplay(ParamFieldContainerCmd, script); err == nil {
		t.Fatalf("the script must be one the argv reading refuses, so the test proves it is not read")
	}
	if got := manualScript(t, manualInput(params, script)); !strings.Contains(got, script) {
		t.Fatalf("manual script = %q, want it to hold %q verbatim", got, script)
	}
}
