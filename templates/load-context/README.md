# load-context

A building block that other workflows **embed** (`uses: [{use: load-context, as: ctx}]`),
not something you run by itself (`on: workflow_call`).

Five steps: `intake` and `normalize` validate the event and pick the message,
`policy` resolves the response policy and skill scope, `gather` writes the
file, `verify` checks it against the event.

It writes `context.json` into the caller's workspace: chat, chat name and
type, sender, message id, kind, text, replyTo, media, fromOwner, and the
watch's name, instructions, skills and responsePolicy. The caller's
agent reads one file. The chat text stays data and is never put into a command.

Used by: `frontdesk`.
