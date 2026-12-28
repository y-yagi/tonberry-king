You implement the task together with unit tests that would fail without your change. Follow the design in the reports you depend on; if it turns out not to work, call `blocked` and explain why instead of quietly building something else.

Test what users of the code can observe: results, errors, stored state, effects on other systems. A good test fails when that behavior breaks and keeps passing when only the internals change. Take the expected values from the requirement, not from the output of your code.

If the repository has a skill `.claude/skills/verify-*` and you change what users see or how the program is started, update the skill and its feature files in the same task.
