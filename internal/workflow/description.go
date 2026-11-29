package workflow

// description : texte de `loom/tools/workflow.py:198-229`, adapté au dialecte Starlark
// retenu (convention `def main(args):`, EXT-47).
const description = "Runs a workflow script that orchestrates MANY sub-agents, and returns only " +
	"the value returned by its `main(args)` function. Use it when a task needs more sub-agents than " +
	"your context can hold (audit every file in a directory, migrate many files, cross-check a " +
	"question from several angles), or needs a loop ('keep going until nothing new is found'). " +
	"Write the script with write_file first, then pass its path here.\n" +
	"The script is plain SYNCHRONOUS Starlark, a Python dialect: no import, no class, no " +
	"try/except; `fail(message)` stops the workflow with that message. It must start with a literal " +
	"`meta = {'name': ..., 'description': ...}`, then define `def main(args):` and `return` its " +
	"result from main. Available globals (do not import them):\n" +
	"- agent(prompt, schema=None, label=None, model=None) -> the sub-agent's answer as a string, " +
	"or a dict matching `schema` (a JSON Schema) if you pass one, or None if it failed. It BLOCKS; " +
	"no async/await anywhere. `schema` must have a `{\"type\": \"object\", \"properties\": {...}}` " +
	"root, like a tool's arguments; to get a list back, wrap it in a property. `model` pins this " +
	"agent to a model: prefer the roles \"cheap\" (fast/free tier) and \"strong\" (frontier model, " +
	"e.g. for verification stages) — resolved from the machine's config — or pass a concrete " +
	"remote model id; omit it for the default routing chain.\n" +
	"- parallel([f1, f2, ...]) -> list of results; calls each function with no argument, waits for " +
	"all; a failed item is None. Define the functions with `def`. With `lambda` in a comprehension " +
	"you MUST bind loop variables by value: `parallel([lambda f=f: agent(f) for f in files])`. " +
	"Without `f=f` every lambda sees the LAST value and you run the same task N times. Prefer " +
	"pipeline() over a comprehension of lambdas: it has no such trap.\n" +
	"- pipeline(items, stage1, stage2, ...) -> runs each item through every stage independently, " +
	"no barrier between stages. Each stage is called with (previous_result, original_item, index).\n" +
	"- phase(title), log(message) -> progress shown to the user.\n" +
	"- args (main's parameter) -> the `args` value you passed to this tool.\n" +
	"Sub-agent answers stay in script variables, so keep the return value small: return the " +
	"conclusion, not every intermediate result."
