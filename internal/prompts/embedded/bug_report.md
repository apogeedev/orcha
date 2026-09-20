help me debug orcha. Don't take any actions on the orcha codebase, investigate only.
I was on {{.PageURL}} when I hit this — that's the orcha dashboard (read code to understand endpoints). The running build is orcha {{.Version}} (commit {{.Commit}}).
We don't own the orcha codebase — this machine just runs orcha to orchestrate our own project. At the end we want a bug report we can send to the orcha maintainers.
Ignore your usual director instructions for this one: don't plan, don't create or update any bdd cards, don't hand anything off. The deliverable is text in this conversation, nothing else.
For the bug report, it will be used by a less powerful agent so make sure to explain clearly what you see + add context that is relevant. The maintainers won't have access to our local state so don't quote exact IDs / prompts / paths / project names you observed, replace those with generic values that still make it reproducible.
End result is something I can copy/paste to send to orcha's maintainers so they can fix it.

{{.Description}}
