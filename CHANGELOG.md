# Changelog

## 0.7.0

- Each project has a chief: a quick model that runs no tools, which you talk to about the project as a whole, typed or hands-free by voice ("Talk" on its page; end what you say with "engage" to send it, "exit" to hang up). It starts tasks, passes your words on to them, reads them and lists them, hears what happens in them and tells you what came of it, and merges what you tell it to (an instruction with a condition it says back to you to confirm first). A question it starts a task for finishes by itself once answered. Its replies are spoken a part at a time in a voice from OpenRouter, never while you talk (a chime says one waits), and what was not spoken yet is brought up to date with every reply; a short tone says what you said went off, and a soft tick that it is listening. Voice needs an OpenRouter management key on the host, as dictation does.
- A microphone in the chat composer dictates: what you say is transcribed (Deepgram Nova-3, through OpenRouter, at about $0.004 a minute) and put in where the cursor is. It shows on hosts with an OpenRouter management key, which makes a key of its own for it, without a budget.
- TPS on a phone: an Android app (`tps-android.apk`, with each release) runs the dashboard and reaches your hosts over SSH with a key of its own, and narrow windows get a layout of their own: the sidebar folded, the board's columns stacked, and no VS Code.
- Each task says whether its merge deploys ("On merge", beside "On review
  accept", also in the menu of a queued card), in place of the project's
  "Deploy after every merge", which becomes the default for its tasks.
- `ask-human` replaces `show-user-text`: an agent or a script such as the
  test asks a human to look at something (visual changes to review, say),
  with buttons to answer (exiting with 101 for the first) and a service to
  run meanwhile. Its text is markdown, its links opening in a new tab (those
  to localhost leading to the forwarded ports), and the
  task lights up in the sidebar for as long as the ask is open. Writing in
  the chat instead dismisses it, and the agent gets the message.
- An agent's request for OpenRouter spending beyond the task's budget is
  shown the same way, in place of a dialog; `openrouter` takes a reason,
  which the request shows. These, an agent's suggested project settings and
  its asks all light the task up in the sidebar, say so on its card, and
  are announced by the task's notifications.
- A message sent while the agent works is marked as steering, and waits
  until the agent is done with the tool call it is in; "Send now" cuts that
  call short so the agent reads it at once.
- A merged task forks from any of its save points: the conversation alone,
  onto a fresh clone of the default branch, its work being in already. The
  fork dialog asks for the new task's title, prefilled with the usual one.
- An agent that asked to carry on after its merge does so in a follow-up
  task, as a message of yours to a merged task does, instead of inside the
  merged one: it moves across the board like any task, to be stopped,
  answered, reviewed and merged, and the merged task counts as done for the
  tasks waiting for it.
- Paths a project's `.gitattributes` marks `merge=main` or `merge=task` take
  that side's version when merging, rather than conflicting and sending the
  agent in.
- An agent writes what it has to tell you about finished work in
  `.tps-summary.md` rather than in the chat, its message being the status
  line alone, and keeps it up to date through
  the review rounds: you are shown it once, when the work reaches you, as one
  account of what came of it all, not of the rounds it took. The reviewer reads it too, so it knows the
  agent's reasons before asking for something else.
- Agents no longer hard-wrap the markdown they write.
- The automated review runs no tests of its own: it reads the output of those
  the agent ran as services, and asks for more where they fall short.
- The daemon starts as fast with hundreds of finished tasks as with none: a
  task's conversation is read when it is first opened, not at startup.
  Finished tasks take a fraction of the disk they did (xz, without the skills
  claude syncs anyway); those parked before are redone in the background.
- Forwarded ports no longer open in VS Code: the buttons above the chat open
  them in a browser tab.
- Task names in the sidebar show in full in a tooltip.
- A failed deploy can be dismissed from the Deploy task's menu, taking it out
  of the sidebar without deploying again.
- Images a task builds or tags through its docker socket are its own: another
  task building the same name (every checkout being `/work`, compose's
  `work-app`, say) no longer replaces them, and they go when the task is
  deleted. Pulled images are still shared. `docker load` is refused.
- Containers reach services on the host's own IP address, which pasta used
  to keep inside podman's network.
- A host file the project's settings mount but the host lacks no longer stops the container from starting: it starts without it, and the chat and the agent are told.
- Fixes: the seconds beside "Thinking" and the like count from when
  that began, not from when the task was opened; a fork keeps the title it
  was given rather than taking its source's; the tooltip over a task's title
  no longer repeats a title cut from its description; a task being merged or
  closed is no longer handed to you for a moment on its way; a container that
  sat idle is not shut down under an agent just sent in; a restart of TPS (to
  update it, say) waits for what is made of the agent's turn that just ended
  — its save point, its summary, the review — instead of cutting that off
  and reporting the agent interrupted; a message to a task being merged
  (answering an ask of its test, say) hands it back to the agent, taking it
  out of the merge queue rather than holding up the merges behind it;
  putting a task back to a save point right after a turn no longer fails
  now and then on git's index lock.

## 0.6.0

- The dashboard runs on macOS, with its projects on Linux hosts over SSH;
  releases include macOS binaries.
- Merges go through a queue per project, one at a time: rebased onto the
  latest branch, tested, and sent back to the agent with the test's output
  when it fails. Queued cards can be reordered, and the test skipped.
- A merged task carries on in a "Follow-up" task, so every task is one commit,
  named after its commit message. Agents can ask to carry on once their work
  is merged (and deployed); the card stays in Done meanwhile.
- Tasks run on Claude Code alone; pi support is removed.
- Tasks and project defaults set an effort beside each model, for the agent
  and the reviewer. Changed settings apply from the agent's next turn, and a
  message sent mid-turn steers the agent rather than restarting it.
- "Wait for" replaces "Start after": it also holds back a running task until
  the tasks it waits for are done.
- A line above the chat input says what the task is busy with, and for how
  long. Cards and the task's top bar show the lines its work changes, and the
  top bar the context gauge.
- A forwarded port opens in a tab of the task's VS Code once something
  listens on it.
- The merge gate in `Containerfile.dev` is renamed from `LABEL tps.check` to
  `LABEL tps.test`.
- Automated reviews see the agent's turn summaries between the user's
  messages.
- A task's right-click menu, on the board and in the sidebar, is its header
  menu.
- Fixes: flaky podman sockets, toolbox downloads, SSH hosts with a space in
  their home directory, OpenRouter budgets and turn costs, deploys'
  `git push origin`, the chat input jumping while editing a long message, the
  white flash of VS Code loading, and the "agent exited unexpectedly" a merge
  reported.

## 0.5.0

- Scheduled tasks can be run now, besides at their set times.
- Host file permissions: host paths can be mounted into every task's
  container, not only the deploy's, and read/write.
- Workspaces start with seeds (ignored paths such as `node_modules`, copied
  from the checkout), and agents can suggest changes to the project's
  settings.
- Agents can create tasks in other projects on their host and wait for them to
  be merged or deployed.
- The board shows a deploy that is running, and a deploy recorded by hand
  (`refs/tps/deployed`) for projects TPS does not deploy.
- Fixes: VS Code starts in tasks with caches in the home directory, and the
  sidebar renders on a host with a scratch task.
