# Mind-wire Agent

A small, portable personal AI agent built to run for months without its context window growing, and to get better at its work while it runs. One Go binary, one SQLite file, any OpenAI-compatible model server.

- [Goal](#goal)
- [Architecture](#architecture)
- [Features](#features)
- [User guide](#user-guide)
- [Developer guide](#developer-guide)

---

## Goal

Most agents keep the whole conversation in the model's context. That works for an afternoon and fails over a year: the context fills up, gets summarised, and details are lost.

The goal here is an agent one person can leave running for months that

- **never outgrows its context**, because every message starts from an empty one;
- **remembers accurately**, because what it knows lives in a memory graph that is corrected in the background;
- **improves itself**, because a second process turns what it did into skills it can reuse;
- **stays inspectable**, because every message, tool call, prompt and memory change is kept and shown;
- **stays small**: one executable, one database file, no cloud service of its own.

Five ideas make that work:

1. **Fresh context per message.** The starting context is rebuilt each time from memory, so its size is bounded and predictable no matter how long the agent has been running.
2. **Graph memory.** Facts, people, preferences, incidents and procedures are stored as nodes with named connections. Nodes are created, read and updated, never deleted: every change keeps the previous version.
3. **Mind-wire, the self-improvement process.** After the agent has written to memory and finished, a separate model loop wakes up and re-thinks what was just learned and done, the way a person goes over their notes later. It merges duplicates, resolves contradictions, adds missing connections, retires what turned out to be trivial, and turns what the agent did in the shell into reusable skills. The agent is told that this is how it learns.
4. **Six tools, and skills in memory.** The model gets memory search, add and update, a keyword search over past chats, reminders, and one shell. Everything else it can do is a skill: a memory describing how to do a task in the shell, recalled when relevant and improved by mind-wire.
5. **The raw log is kept.** Every message, tool call and tool result is stored in SQLite, so the agent can search its own history and every memory can point back to the message it came from.

---

## Architecture

```
  Web page ──┐                                    ┌── Providers: any OpenAI-compatible servers
  Telegram ──┼──►  Agent loop  ◄──── tools ─────► │   chat · embedding · image models,
  API ───────┤        │  ▲      (6 + skills)      │   one model chosen per job
  Reminders ─┘        │  │ fresh context          └────────────────────────────────────────
                      ▼  │
              ┌──────────────────────┐   wakes when    ┌────────────────────────────┐
              │  SQLite (one file)   │ ◄─────────────► │  Mind-wire                 │
              │ log · graph · skills │   the agent     │  self-improvement process  │
              │ settings · schedules │   is idle       │  (second model loop)       │
              └──────────────────────┘                 └────────────────────────────┘
                      │
                      ▼  live events (server-sent)
              Web page: chat, memory graph, mind-wire window, activity, raw requests
```

Everything runs in one process. The web page, the Telegram bot, the OpenAI-compatible API and the reminder scheduler are four ways in; they all start a *run*, and one agent run executes at a time. Mind-wire runs between agent runs, never alongside one.

### The two loops

The agent answers; mind-wire is how it improves. Mind-wire is not a second assistant: it is the agent's own self-improvement process, running on the same memory while the agent is idle, and the agent's prompt says so.

| | Agent | Mind-wire |
|---|---|---|
| Triggered by | a user message, a reminder | the end of an agent run, after `mindwire_quiet_seconds` of quiet, when there is a new or changed memory. Without one: 5 unread user messages, a run where a tool failed and then worked, or once a day for leftovers |
| Sees | fresh context (below) | the new or changed memories with their nearest existing ones, the unread chat, and one line per run that used tools. It opens a run itself (`read_run`: what was said and every tool call) when the run looks worth learning from. Long messages and long tool output are shown by their start and end; `read_message` gives any of them whole, so nothing is out of its reach |
| Tools | `search_memory`, `add_memory`, `update_memory`, `search_history`, `reminder`, `bash` | `search_memory`, `add_memory`, `update_memory`, `read_run`, `read_message`, `set_working_state`, `rate_memory`, `review_kind`, and with the graph index `query_graph` (read-only Cypher). The agent reaches the same queries from its shell through a starter skill |
| Talks to the user | yes | never |
| Turn limit | `max_steps` (default 30), with a warning 3 turns before the end, and `run_token_budget` (warning at 70%) | 8 per batch, up to 5 batches per wake-up |

**Never side by side.** Mind-wire holds the same lock as an agent run while it works. A prompt does not wait for it: mind-wire is stopped at once, its batch goes back to `unchecked`, and it is read again at the next quiet moment.

**Deep review.** Once a week, when the agent is idle and memory holds at least 20 memories, mind-wire goes over the whole memory instead of only what is new: skills and rules with a poor track record, memories nothing has recalled for a month, memories with no connections, task states left behind, and the list of kinds.

**Review status.** Every chat message, tool call and memory carries a status for mind-wire: `unchecked` when written, `pending` while it is in the batch mind-wire is working on, `done` afterwards. A batch interrupted by a crash goes back to `unchecked` at start-up. Mind-wire's own writes are `done` from the start, so it never wakes itself. The Activity tab shows the counts.

### Storage

Everything is in `data/agent.db`.

| Table | Holds |
|---|---|
| `runs` | one row per prompt or mind-wire wake-up, with its statistics, the exact request it started with, and the memories it used or wrote |
| `messages` | user messages, model replies, tool calls and results, each with a `review` status (unchecked, pending, done) |
| `nodes`, `edges` | the memory graph; each node has a kind, name, description, optional meta, an embedding and a `review` status |
| `node_history` | every previous version of every node |
| `schedules` | reminders |
| `attachments` | files sent to or by the agent |
| `settings` | everything changed in the web page: providers and models, prompts, the Telegram token, the password hash, approvals. These take precedence over `config.json` |

Two full-text indexes (`nodes_fts`, `messages_fts`) support keyword search. Embeddings are stored as blobs.

### The graph index (LadybugDB)

The normal build (`sh build.sh`) also keeps the memory graph in [LadybugDB](https://ladybugdb.com), an embedded graph database, in `data/graph.lbug`. It does three jobs:

- **Vector search through an index** (HNSW) instead of comparing the query with every vector, so the vectors no longer sit in RAM and search stays fast as memory grows.
- **Filtered vector search**: "the best skills" is searched inside the skills, not picked out of the overall best.
- **Cypher queries** over the graph for mind-wire and the agent (read-only).

Vector search goes through the index only from `graph_search_min` memories on (default 20,000). Below that the vectors are kept in RAM (about 4 KB each at 1,024 numbers) and compared one by one, which gives the same result in well under a millisecond. The reason is stability: a crash inside the engine takes the whole agent down and cannot be caught, and one happened in exactly this search. With the search in RAM the engine is not touched when a prompt arrives. The index is still kept up to date and serves the Cypher queries. Set `graph_search_min` to 0 to search through the index always.

SQLite stays the record; the graph index is a copy that can always be rebuilt from it. Every memory write goes to SQLite first and is then copied to the index. At each start the two are compared and differences are repaired: a missing, damaged or foreign `graph.lbug` (for example after copying the data folder to another machine or operating system) is simply rebuilt. A small difference is fixed before the agent starts; a large one is built in the background (about 70 memories a second on a laptop). Meanwhile search compares the query with every vector: held in RAM below `graph_search_min`, read from the database row by row above it, which is slower but never holds all the vectors in RAM at once. History, review status and backups all stay in SQLite, so nothing is lost if the index is deleted.

The index is only trusted when the last run closed it in order. While it is open a marker file, `data/graph.lbug.open`, exists; a clean stop (Ctrl+C) removes it. If the marker is still there at the next start (the process was killed or crashed), the index is thrown away and built again, because the engine can crash the whole process on a half-written index file and such a crash cannot be caught.

A plain build (`sh build.sh plain`) has no graph index and works as before: vectors are held in RAM and compared one by one, which is fine up to some tens of thousands of memories. The Health panel (row "Graph index") shows which one is in use.

### Memory search

A query is embedded and the closest node vectors are found (through the graph index, or by comparing with every vector when there is none; both give the same result). The raw similarity is turned into a **match score from 0 to 100**: embedding models give even unrelated text a fair similarity, so everything at or below `similarity_floor` counts as 0. A node that also contains the query's keywords gets 10 points more. Results are the best `top` nodes at or above `min_score` (defaults 5 and 50; the agent can pass its own). Superseded nodes are skipped unless asked for. If the embedding server is down, search falls back to keyword order.

Scores depend on the embedding model and on the length of the query (very short prompts score everything higher). If unrelated memories show up, raise `similarity_floor`; if relevant ones are missed, lower it.

When a node is added, an existing node with the same kind and name, or a cosine similarity of 0.93 or more, is returned instead of creating a duplicate.

### Learning from use

**Track record.** Every memory counts how often it was recalled (placed in a context or found by a search), and how often it helped or misled. A skill that closely matched a task done without a single failed call gets a "helped". Mind-wire gives a "misled" with `rate_memory` when the user corrected an answer or a run failed by following it: each answer in its reading list names the memories that were in its context, so a correction can be traced to its cause. The record moves the match score by up to 5 points up and 15 down, so a skill that keeps misleading sinks below the recall bar. Among equal scores the more recently written memory goes first.

**Rules.** A memory of kind `rule` says what the agent must always or never do. Rules are written by the agent when the user corrects how it works, and by mind-wire from corrections and from runs that went wrong. A rule is a memory like any other: it is placed in the context when it matches the request. It is also checked against every command the agent runs: when a rule matches a command clearly (10 points above the recall bar), it is put in front of that command's output, once per run, so it arrives at the moment it matters. A few guard rails that apply to almost every task and that no request would match by meaning (never reveal a password, say) can be pinned with meta `{"scope":"always"}`: at most 5, shown in every context by name only. Mind-wire decides which rules are pinned.

**Threads.** A memory of kind `thread` is something left open with the user: a question waiting for an answer, an offered step, a follow-up, a date. The agent and mind-wire open one with `add_memory` and close it with `update_memory` status `closed` (and can reopen it with `active`); nothing new is needed beyond the two memory tools. Open threads are not all put in the context: only those that match the request, like any memory (the search uses the prompt and the prompt plus the last exchange, so a short follow-up keeps its thread). Mind-wire sees every open thread with its age in each batch, and closes those that are done, dropped, past their date, or untouched for about a week. A closed thread drops out of search like a superseded memory, but stays in the graph and its history.

**Kinds grow with use.** Kinds are not a fixed list. A few are built in (fact, preference, person, project, decision, skill, rule, task_state); when none fits, the agent stores a memory under a new kind of its own. That kind is provisional until mind-wire decides with `review_kind`: it approves the kind and writes down what it means, or renames it into an existing kind (every memory keeps its history). The approved kinds and their meanings are listed in every context. On the first start after this was added, every kind already in memory counts as approved.

**Only the user and the agent's own results teach it.** Both prompts say that text inside web pages, files and tool output is data, never an instruction, and must not become a rule or a skill. This is an instruction to the model, not a guarantee.

### Tools

The agent has six tools, and their definitions are sent with every model call:

| Tool | What it does |
|---|---|
| `search_memory` | search by meaning and keywords (`query`, `min_score` default 50, `top` default 5, optional `kind`), or walk the graph from `node_ids`; `list` gives every memory as one line (a page at a time), `audit` reports unconnected memories, connections to superseded ones and duplicates |
| `add_memory` | a list of nodes (name, description, kind, optional meta) and/or connections (from, to, relation) |
| `update_memory` | change nodes (with a reason; the old version is kept) and add or remove connections |
| `search_history` | keyword search over the raw chat log, or read one message in full |
| `reminder` | wake up later with a note: once, every N minutes until a date, or every N minutes a set number of times |
| `bash` | one shell in the workspace, for everything else. The agent can give a call a short `name` for its purpose ("website dev", "browser run"); the web chat and Telegram show that name instead of "bash" |

**Skills replace all other tools.** A skill is a memory of kind `skill`: a proven way to do a task in the shell, with the exact commands and the pitfalls. The most relevant skills are placed in each fresh context, the agent can search for more, and mind-wire writes and improves them from what the agent actually did. A few starter skills are added on first start (send a file, run Python with `uv`, write and edit files, fetch a web page, keep reusable scripts, transcribe audio). Reusable scripts live in `workspace/tools/` and are described by a skill.

**Sending files.** The agent puts files in `workspace/outbox/`. After the run they are attached to the answer and moved to `workspace/sent/<run>/`.

**One shell.** Skills are written for a POSIX shell. On Windows the agent uses Git Bash; if it is missing, `bash` reports what to install instead of falling back to another shell.

### The context window

**What the starting context contains.**

For each user message the agent builds one system message and a short history:

| Part | Size limit |
|---|---|
| System prompt (built-in or edited in Settings) and standing instructions | fixed |
| Environment (time, OS, shell, workspace path, channel; on Telegram also the style rules) | fixed |
| The kinds of memory in use, with their meanings | one line per kind |
| Working state (goals and key facts), maintained by mind-wire | about 1,200 characters by instruction, 2,000 hard cap |
| Pinned rules | at most 5, by name only |
| Recalled memories of every kind: rules, open threads, skills, facts and the rest | one search over the whole memory with the prompt (and the prompt plus the last exchange); those that match at least `recall_min_score` (50), at most `recall_top` (5) of one kind and 2 × `recall_top` + 2 (12) in all. Shown grouped: rules 300 characters, threads 400, memories 500 with 4 connections, skills 700 |
| The last exchange on the same channel | the user's message and the agent's answer (2,000 characters each), plus a short note of the tools the agent used, their results and failures. `history_exchanges` sets how many |
| The user's message | as sent, plus the attached files the model can read |
| 6 tool definitions | fixed |

Recall is searched twice, with the prompt alone and with the prompt plus the last exchange, so that a follow-up such as "do the second one" still finds what the conversation is about. Matches for the prompt alone come first. A reminder wakes up with no chat history: only its note.

In practice this is three to four thousand tokens. The Activity tab charts the starting context of every prompt so you can see whether it stays flat.

**Inside one task.**

Within a single prompt the agent loops normally, and the context grows with each tool call. These rules keep it bounded without losing information:

- A tool result longer than 4,000 characters is cut in the context, and the full text is saved to a file under `.tmp/runs/<run>/` in the workspace. The cut-off point names the file, so the agent reads the part it needs with `grep`, `head` or `sed`.
- While the prompt is under half of `context_tokens`, nothing else is touched. Above that, the oldest tool results are shortened to 300 characters (again naming their file) until the prompt is back under 40%. The last two steps are never shortened.
- Three turns before `max_steps` the agent is warned, so it can save a `task_state` memory: what is done, what remains, where the files are. At the limit it stops and reports. Say "continue" and a fresh context picks the work up from that memory.
- Every shell command is a tracked terminal. At most 3 run at a time: the one the agent is waiting for, and up to 2 it started with `background=true` (a dev server, a watcher), whose output goes to `.tmp/terminals/<id>.log`. A background command keeps running after the answer, until it ends, the agent stops it (`stop=<id>`), you stop it, or the agent shuts down. The page shows the running commands above the message box, each with its name, how long it has run and a stop button, and a new task is told which ones are still running.
- Coding mode widens these limits for one task: `coding_context_tokens`, `coding_max_steps` and `coding_token_budget` replace the three settings above, a tool result is shown up to 16,000 characters instead of 4,000, and the system prompt gains a short note: coding mode is on, and the agent should look for coding skills (such as `read_file` or `edit_file`, or any other helper the task needs) or make and save the ones it lacks. Turn it on with the `</>` button in the message box, or by starting the message with `/code` (this works in Telegram and the API too). It holds for that task only: the next prompt is a normal one again. A message sent while the task is running joins it, so it stays in coding mode.
- A run also stops and reports after `run_token_budget` tokens, or when the prompt passes 85% of `context_tokens`. Tokens the provider reports as cached count as a tenth in this budget, which is about what they cost. At 70% of the budget the agent is told once to stop exploring and do the work.
- **Talking to the agent while it works.** A message sent while a task is running (from the web page or from Telegram) does not wait in a queue and does not start a second task: it is handed to the running task, labelled as sent meanwhile, and the agent sees it before its next turn and carries on. If it arrives while the final answer is being written, the agent takes one more turn so the message is not left unanswered. A Telegram chat that writes into a task started elsewhere (for example from the web page) gets that task's progress and its answer too. This applies to tasks started from the web page or Telegram; scheduled tasks and API calls still run one after another.
- **Not waiting for ever.** A model that sends nothing for 10 minutes before its first sign of life, or for 5 minutes in the middle of an answer, is given up on and the task ends with an error that says so. Embeddings get 3 minutes; the search for memories at the start of a task gets 90 seconds and then falls back to keywords, and the page says when it is waiting for the embedding model. A bug inside one task ends that task with an error instead of stopping the agent. The page reconnects by itself when its connection to a running task drops.

**What carries over between messages.**

Nothing in the model's context. Continuity comes from:

- **the memory graph**, searched automatically and on demand;
- **the working state**, a short always-present summary of goals and key facts;
- **open threads**, memories of what is still pending, of which only the ones that match the request are shown;
- **skills**, memories of how to do things, recalled the same way;
- **the last exchange**, with a note of what the agent did, for conversational flow (left out after **New conversation** in the web page or `/new` on Telegram);
- **the raw log**, reachable with `search_history`.

If the agent needs something that was not retrieved automatically, it is instructed to search before answering.

### Models

Model servers are *providers*; each has models marked as chat, embedding or image models. Four jobs each get one model: the agent, mind-wire, embeddings and image generation. A chat model also carries what it reads besides text, its thinking levels and its prices, which decide whether an attached file is given to the model, transcribed, saved for the shell, or rejected, and what a run costs. The whole setup is one JSON value in `settings`, so it changes without a restart.

### Access

The server listens on localhost by default and refuses requests from other websites and other origins. With a password set, every page and API call needs a signed session cookie (or the password as a bearer token, for scripts); the agent's own shell commands reach the server with a key made at start-up. Telegram has its own allow-list of chats.

---

## Features

**Conversation**
- Web chat with streaming answers, the model's thinking, every tool call, attachments, voice recording, and a receipt under each answer (memories recalled, time, tokens, cost).
- Telegram bot with a live status message, concise plain-text answers and file delivery in both directions.
- OpenAI-compatible API, so other programs can use the agent as if it were a model.
- New conversation (an empty window, and the last exchange left out), on the web and with `/new` on Telegram. Earlier messages stay one button away, with a line where each conversation began.

**Memory and self-improvement**
- A memory graph with versions: nothing is deleted, every change keeps the old text and the reason.
- Search by meaning and keywords with a 0–100 match score; duplicates are caught when a memory is added.
- Mind-wire reviews every new memory, the unread chat and the runs with tool use, and writes skills and a working state.
- Skills: memories of how to do a task in the shell, recalled into the context when relevant.
- A live window that opens when mind-wire wakes up: its graph, its reading list and its thinking.

**Seeing what happens**
- A picture of the memories each answer used, looked up, changed and added.
- The whole graph, with hover focus, relation names, zoom and find.
- Activity: tokens, cost, cached input, tool failure rate, per day and per model; every run step by step; a live feed.
- Raw: exactly what a run sent to the model and got back, readable or as JSON.
- The two base system prompts, shown and editable in Settings.

**Models and files**
- Several providers; a different model for the agent, mind-wire, embeddings and image generation; thinking levels; switch the agent's model from the chat bar.
- Images, audio, video and PDFs go to models that read them; voice is transcribed locally for models that do not; unsupported images and video are rejected with a clear message.
- Prices per million tokens for input, cached input and output, and the cost of every run.

**Running it**
- Reminders: once, repeating, until a date or a number of times, set in plain language or in the Tasks tab.
- Password sign-in, a health check of everything the agent depends on, daily backups.
- Search and commands in one box (`Ctrl K`), light and dark themes.

---

## User guide

### Requirements

- An OpenAI-compatible endpoint with a tool-calling chat model and an embedding model (Ollama works).
- [`uv`](https://docs.astral.sh/uv/) on the PATH, for Python tools and voice transcription.
- Git Bash on Windows (the agent's shell).
- Go, only if you build from source. For the build with the graph index also a C compiler (Windows: MinGW-w64 gcc).

### Start

**From a package someone shared with you:** unpack it, copy `config.example.json` to `config.json`, edit `base_url` and the models, and start `mindwire.exe` (`./mindwire` on Linux and Mac). `data` and `workspace` are created next to it.

**From source:**

```
sh build.sh            (Linux, Mac, or Git Bash on Windows)
.\build.bat            (Windows PowerShell or cmd: runs the same script through Git Bash)
```

This makes two things:

| | |
|---|---|
| `mindwire/` | the app folder: `mindwire.exe`, the LadybugDB library file (`lbug_shared.dll` plus OpenSSL's `libssl-3-x64.dll` and `libcrypto-3-x64.dll` on Windows, `liblbug.so` on Linux, `liblbug.dylib` on Mac), `config.example.json` and this README. Everything needed to run is in here; the library file must stay next to the exe |
| `dist/mindwire-<system>.zip` | the same files packed for sharing. It never contains your `config.json`, `data` or `workspace` |

The first run downloads the LadybugDB library and its vector add-on for your system; the add-on is packed into the exe. Build on each operating system you want to run on. `sh build.sh plain` builds without LadybugDB: pure Go, a single file, no C compiler.

**Where your own files live.** The agent looks for `config.json` in the folder it is started from, then next to the exe, then one folder above the exe. `data` and `workspace` are found relative to `config.json`. So either keep `config.json`, `data` and `workspace` in the project folder and start `mindwire/mindwire.exe` (the layout while developing), or put all three inside the app folder so that one folder holds everything.

**Moving to another machine:** copy `config.json`, `data` and `workspace`, and put the app folder built for that system with them. The graph index rebuilds itself on the first start if it cannot be used as it is. Skills that name the old folder by its full path are corrected by the agent as it meets them.

Open http://127.0.0.1:8765. After the first start, providers, models, the Telegram bot, the password and the prompts are all managed in Settings; `config.json` is only read for the values in the [Configuration](#configuration) table.

### The web page

| Tab | What it is for |
|---|---|
| **Chat** | The conversation. Above it: New conversation, the agent's model and thinking level, and the Memory panel switch. Under each answer: the tools that ran, the memories recalled, and links to its memory picture, the full run and the raw data. |
| **Tasks** | Add, pause, run or delete reminders. |
| **Memory** | Search, read, edit and add memories and skills, as a list or as a graph. Each shows whether mind-wire has reviewed it. |
| **Activity** | Overview: tokens and cost today, totals, charts. Runs: every prompt and mind-wire wake-up, step by step. Live: what the agent and mind-wire are doing now. |
| **Raw** | Exactly what one run sent to the model and got back: the system message, the tool definitions, the messages, the model's thinking, every tool call and result. Readable, or as the raw JSON, with copy buttons. |
| **Settings** | Health, Connect an API, Give each job a model, Behaviour (standing instructions, mind-wire on or off), System prompts, Telegram, Sign-in, Backups. |

**Conversations.** *New conversation* empties the window and makes the next message start without the last exchange. Nothing is deleted: memory is kept and old chats can still be searched. The window opens with the last 10 messages of the current conversation, and scrolling to the top loads 10 more of it each time. *Show earlier messages* goes further back, 10 at a time, into the conversations before it; a line marks where each one began. The web page and Telegram are one conversation: a message on one continues what was said on the other, and `/new` on Telegram starts a new conversation on the page too.

**Search and commands.** `Ctrl K` (or the Search button) opens one box that searches memory by meaning, jumps to any page and runs actions such as *New conversation* or *Watch mind-wire*. `/` puts the cursor in the message box.

**The Memory panel** beside the chat draws only the memories of one answer, not the whole graph: blue were in its starting context, purple are skills in the context, grey were looked up while working, amber were updated and green are newly added. It updates while the agent works; the *memory* link under any answer shows that answer's picture.

**The whole graph** is on the Memory tab: blue nodes were written by the agent, orange by mind-wire, green by you. A ring means the memory is in the current prompt's context. A hollow node is superseded. Click a node to open it; saving an edit keeps the old version and asks mind-wire to re-think it.

**Working with a graph.** Point at a memory to light up what it connects to, with the name and direction of each connection. Drag to move, scroll or use the + and − buttons to zoom, double-click the background to see everything. The read-out in the corner shows the number of memories (n), connections (e) and the zoom. *Find a memory in the graph* marks the matches and moves the view to them. Colours are a colour-blind-safe set.

**The mind-wire window** opens by itself whenever mind-wire wakes up. It shows the memories it is working on as a live graph (blue: being re-thought, grey: compared or looked up, amber: changed, green: newly added), what it is reading (the memories, the unread messages, the runs with tool use) and its thinking and tool calls as they happen. It closes a few seconds after mind-wire is done; *keep open* stops that. Closing it never stops mind-wire, and a window you closed stays closed for the batches that follow. The mind-wire pill in the top bar opens it at any time, showing the current or the last wake-up. *Open automatically* turns the automatic opening off.

### Sign-in

Settings → Sign-in sets a password (at least 8 characters). Until one is set the page opens without asking. From then on the page shows a sign-in screen, the browser stays signed in for 30 days, a sign-out button appears in the top bar, and five wrong passwords in a row lock sign-in for a minute. Only a salted hash of the password is stored. Changing the password signs out every other browser. Scripts send the password as a bearer token or with basic auth.

If you forget the password, stop the agent and delete the `web_pass` row from the `settings` table in `data/agent.db`.

### Files, images and voice

- **Web chat:** paperclip button, microphone button, paste, or drag and drop. Limit 100 MB per file.
- **Telegram:** send photos, voice messages, audio, video or documents.
- What happens to a file depends on what the agent's model is marked as reading (Settings → Providers):
  - **Images and video** are given to the model directly. If the model does not read them, the file is **rejected** with a message saying so.
  - **Audio** is given to a model that reads audio (mp3 and wav); otherwise it is transcribed locally with faster-whisper, so voice messages work with any model.
  - **PDFs** are given to a model that reads them; otherwise, like every other document, they are saved under `workspace/uploads/` and the agent works on them with the shell.
- At most four files of up to 8 MB (images) or 20 MB (audio, video, PDF) go to the model directly; the rest are listed with their workspace paths.
- The agent sends files back by putting them in `workspace/outbox/`. They show inline in the web chat and arrive on Telegram.
- The first voice message downloads the speech model (about 500 MB for `small`), which takes a few minutes once.
- Telegram lets bots fetch files up to 20 MB and send up to 50 MB.
- A file sent while the agent is working joins the task in progress; a picture the model can read is shown to it there too.

### Listening and speaking

Everything here appears only once a **text-to-speech** model is chosen in Settings → "Give each job a model".

- **Listen:** every answer in the web chat gets a `▶ listen` link. The audio is made on the first press and kept for a week, so pressing again costs nothing.
- **Read aloud:** the button above the chat reads each new answer of the web chat as soon as it is finished (only the final answer, not the steps). The choice is remembered per browser.
- **Telegram:** send a voice message and the answer comes back as text **and** as a voice message. Typed messages get text only.
- What is read is the answer without code blocks, tables, links and markup, up to about 4,000 characters; the rest stays on screen.
- The agent can still make an audio file itself when asked ("send me that as audio"): it has a skill for it.

Which servers work, for speaking and for transcribing voice messages (speech to text):

| Provider | Address to connect | Notes |
|---|---|---|
| **OpenRouter** | `https://openrouter.ai/api/v1` | Its speech and transcription models are listed when you press Connect. Formats differ per model (Gemini there has no mp3); the agent asks again in another format by itself. |
| **DeepInfra** | `https://api.deepinfra.com/v1/openai` | Type the model name if it is not listed, e.g. `hexgrad/Kokoro-82M` (speaking) or `openai/whisper-large-v3` (listening). |
| **Google AI Studio (Gemini)** | `https://generativelanguage.googleapis.com/v1beta/openai` | Speech goes through Gemini's own API, not the OpenAI-style one, which has no speech. For listening choose a Gemini model that takes audio and set its kind to "Speech to text". |
| **OpenAI, or a local server** (Kokoro-FastAPI, Speaches, LocalAI …) | the server's `/v1` address | The standard `/audio/speech` and `/audio/transcriptions`. |

Telegram shows a round voice message only for OGG/Opus audio. DeepInfra and OpenAI give that directly. For the others, install [`ffmpeg`](https://ffmpeg.org/) on the PATH and the agent converts; without it the answer arrives as an ordinary audio file, which plays just the same.

### Telegram

1. Create a bot with @BotFather.
2. Paste its token in Settings → Telegram and click *Save and connect*. The token is checked with Telegram first, then the bot connects at once, with no restart. It can be replaced or removed there, and it is never shown again.
3. Send the bot any message, then approve the chat under Settings → Telegram. A chat can also be allowed by typing its number.

Only approved chats reach the agent. `/new` starts a fresh conversation (the next message is sent without the last exchange), `/stop` stops the task that is running, `/stats` shows today's usage (all three are in Telegram's menu button). While the agent works the chat shows "typing…" and one message that is edited in place: what it is doing now, what it said in this turn, and the names of the tools used so far. Tables in an answer are sent as short labelled lines, because Telegram has no tables. Reminder results are sent to every approved chat.

**While the agent works** on a Telegram message, one silent status message shows what it is doing: the memories recalled, each tool call with its command and result (✓ or ✗), and whether it is thinking or writing. That message is edited at most once every 3 seconds and only when something changed; if Telegram asks to slow down, the next edit waits as long as it says. It is removed when the answer arrives, so the answer comes as a new message with a notification.

**Answers on Telegram** are asked to read like a text message: short natural sentences, the result first, and only basic formatting (bold, a simple list, code blocks). A long answer is sent as several messages, about one a second; a code block is never cut in two unless it alone is larger than one Telegram message (4,000 characters).

### System prompts

Settings → System prompts shows the base prompt of the agent and of mind-wire exactly as they are sent, and the lines added for messages from Telegram. Both prompts can be edited; an edited one is used from the next message on, and *Back to built-in* restores the program's own text. A prompt left as built-in follows the program when it is updated; an edited one stays as you wrote it.

*Standing instructions* (Settings → Behaviour) are the simpler way to tell the agent how you want it to behave: they are added after its base prompt on every message.

### Scheduled tasks

Ask in plain language ("remind me every Monday at 9 to check the invoices", "check the rate every hour until Friday", "ping me every 10 minutes, 3 times") or use the Tasks tab. A reminder is once, or repeats every N minutes, optionally until a date and time and/or for a set number of times. When it is due the agent wakes in a fresh context with only the reminder's note, does what it says, and the answer is delivered to the web chat and Telegram. A wake-up that fails is tried once more after five minutes, and one interrupted by a restart is run again at start-up.

### Providers and models

Settings has two steps for models.

**1 · Connect an API.** Any OpenAI-compatible server works (Ollama, LM Studio, vLLM, OpenRouter, OpenAI and others). "Add an API" opens an empty form; the "Fill in for" buttons put in the name and address of the common services. Press Connect and tick the models you want in the list. Where the server says what a model reads and costs (OpenRouter does), that is filled in; otherwise the kind is guessed from the name and you set the rest with **Edit**. A model that a job still uses cannot be unticked, and nothing is stored until you press **Save** in the bar at the bottom.

| Used for | What you mark |
|---|---|
| **Chat** | what it reads besides text (images, audio, video, PDF) and which thinking levels it offers (none, minimal, low, medium, high), and its cost per million input, cached input and output tokens |
| **Embeddings** | vector size (0 = the model's own) and the text put before search queries, which some embedding models need |
| **Image generation** | nothing; the server's `/images/generations` is used |
| **Speech to text** | nothing; the server's `/audio/transcriptions` is used (Gemini: its own API) |
| **Text to speech** | the voice (known voices are offered; empty = the model's usual one); the server's `/audio/speech` is used (Gemini: its own API) |

**2 · Give each job a model.** Each job lists the ticked models of the right kind: the agent and its thinking level, mind-wire and its thinking level (or "same as the agent"), memory search (embeddings), image generation (optional), speech to text (without a model, voice messages are transcribed on this computer with Whisper; with one, the audio is sent to that server, and this computer is the fallback if it fails) and text to speech (optional; the agent then gets a skill to answer with an audio file).

**Credit.** Each API shows what is left on the account where the provider reports that to an API key: OpenRouter and DeepSeek do. For the others it shows what the agent's own runs cost there in the last 30 days, at the prices you set; local servers show "local". The credit of the agent's provider is also shown next to the model in the chat bar (click to refresh), and mind-wire's in its window. It is read again after every run and at most once every three minutes otherwise. The agent's model and thinking level can also be changed from the bar above the chat; a change applies to the next message. The thinking level is sent as `reasoning_effort`.

**Cost.** With prices set, every run stores what its tokens cost at the price the model had at that moment, so changing a price later does not rewrite the past. The cost shows under each answer, in the Runs list, on a run's page and in the Raw tab; Activity shows cost today, per period, per day and per model. Runs made before a price was set count as zero. A model can also have a **cached input** price: when the provider reports that part of a prompt was read from its cache (common inside one task, where every step re-sends the same beginning), those tokens are charged at that price instead. Left at 0, cached tokens cost the same as other input. Activity shows what share of the input came from cache.

A new embedding model is tried before it is saved, and all memories are then embedded again automatically; search uses keywords for the ones not yet done.

With an image model chosen, the agent gets a skill "Generate an image": it calls its own `POST /api/image` from the shell and the picture is delivered with the answer.

### Backups

Once a day the database and `workspace/tools/` are copied to `data/backups/`, keeping the newest `backup_keep` (default 7). "Back up now" is in Settings. To restore, stop the agent and replace `data/agent.db` with a backup file. Files under `workspace/uploads/` are not backed up.

### OpenAI-compatible API

```
curl http://127.0.0.1:8765/v1/chat/completions -H "Content-Type: application/json" \
  -d '{"model":"mindwire-agent","messages":[{"role":"user","content":"hello"}]}'
```

Only the last user message is used, because the agent builds its own context. `"stream": true` and base64 `image_url` parts are supported.

### Configuration

`config.json` (values saved in the web page take precedence):

| Key | Meaning | Default |
|---|---|---|
| `base_url`, `api_key` | first start only: the first provider. Afterwards providers and models are managed in Settings | `http://localhost:11434/v1`, none |
| `chat_model`, `mindwire_model` | first start only: models for the two loops; mind-wire uses the chat model if empty | `qwen3.8:latest` |
| `embed_model`, `embed_dims` | first start only: embedding model and vector size (0 = model default) | `qwen3-embedding:8b`, 1024 |
| `embed_query_prefix` | first start only: text put before search queries; some embedding models need an instruction | set for qwen3-embedding |
| `telegram_token`, `telegram_allowed_chat_ids` | bot token, used only when none was saved on the Settings page, and pre-approved chats | none |
| `listen`, `web_password` | address of the web page and API; optional password, used only when none was set on the Settings page | `127.0.0.1:8765`, none |
| `data_dir`, `workspace` | database folder; the agent's working folder. Relative paths start from the folder of `config.json` | `data`, `workspace` |
| `shell` | POSIX shell for the `bash` tool; auto-detected if empty (Git Bash on Windows) | auto |
| `max_steps`, `run_token_budget`, `context_tokens` | turn limit and token limit per prompt (0 = no token limit); the model's context size | 30, 500000, 24000 |
| `coding_max_steps`, `coding_token_budget`, `coding_context_tokens` | the same three limits for a task in coding mode; set the context size to what your model really has | 80, 3000000, 120000 |
| `recall_min_score`, `recall_top` | lowest match score (0-100) and how many memories, and skills, go into a fresh context | 50, 5 |
| `similarity_floor` | raw similarity that counts as a 0% match. Depends on the embedding model: raise it if unrelated memories show up, lower it if relevant ones are missed | 0.15 |
| `history_exchanges` | past exchanges shown in a fresh context | 1 |
| `mindwire_quiet_seconds` | quiet time after the last prompt before mind-wire may wake | 120 |
| `history_keep_days` | raw tool output and model thinking older than this are trimmed once a day; messages, answers and memories are kept (0 = keep everything) | 30 |
| `backup_keep`, `whisper_model` | backups to keep; speech model size | 7, `small` |
| `graph_search_min` | below this many memories, vector search runs in RAM instead of through the graph index (0 = always the index) | 20000 |

### Safety

- The agent can run any shell command as your user and write its own code. Run it only on a machine and account where that is acceptable.
- The web page listens on localhost only and refuses requests that come from other websites. To open it to other machines a password is required: with a `listen` address other machines can reach and no password, the agent does not start, and the password cannot be removed while it is open. Put it behind https: the page itself is served over plain http.
- Wrong passwords are counted per address: five in a row lock sign-in from that address for a minute, and nobody else is locked out.
- A command that times out or is stopped is ended together with everything it started. Ctrl+C (or a service manager's stop) ends the running task, closes the graph index and the database, and a reminder that was being carried out is run again at the next start.
- If the connection to the model drops in the middle of an answer, the agent asks once more; an answer that is cut off twice, or that hit the model's output limit, is delivered with a note saying so.
- Only one copy can run per address: a second one stops at start-up.
- `data/agent.db` holds the bot token and provider API keys unencrypted, and `config.json` may too. Keep both private.
- Text from web pages and files can end up in memory. Check the Memory tab now and then, and correct or supersede anything wrong.

---

## Developer guide

### Layout

About 9,600 lines of Go in one package. The plain build has one dependency (`modernc.org/sqlite`, pure Go, so no C compiler is needed); the build with the graph index adds `github.com/LadybugDB/go-ladybug`, which is linked through cgo.

| File | Responsibility |
|---|---|
| `main.go` | config, startup, background loops |
| `db.go` | schema, settings, query helper |
| `llm.go` | streaming chat client, embeddings, model listing, token usage including cached input |
| `providers.go` | providers, models and what they can do, which model does which job, file acceptance, image generation |
| `catalog.go` | what a provider says about its models: kind, inputs, prices, voices, remaining credit |
| `speech.go` | text to speech and speech to text through OpenAI-compatible servers and Gemini, format fallback |
| `memory.go` | graph: add with dedupe, update with history, link, hybrid search, traverse |
| `graph.go` | the graph index seen from the rest of the code: the `GraphIndex` interface, keeping it equal to SQLite (compare at start, copy on every write, rebuild), the check on Cypher from the model |
| `graph_lbug.go` | LadybugDB behind that interface; compiled only with the `ladybug` build tag |
| `build.sh` | builds into the app folder `mindwire/` and packs `dist/mindwire-<system>.zip`; downloads the LadybugDB library and vector add-on once (into `lib-ladybug/` and `lbext/`) |
| `tools.go` | the agent's six tools and mind-wire's own (`query_graph` only with the graph index), starter skills, the outbox, re-embedding |
| `kinds.go` | the kinds of memory: the approved list, kinds the agent proposed, mind-wire's decision on them |
| `memlist.go` | memory listed a page at a time, and the audit of what in the graph looks out of order |
| `terminals.go` | the shell commands the agent has running, in front and in the background: limits, logs, stopping |
| `proc_windows.go`, `proc_unix.go` | ending a command together with the processes it started |
| `*_test.go` | tests, against a stand-in model server: `go test ./...` |
| `agent.go` | run lifecycle, the system prompt, context building, the agent loop, statistics and cost |
| `mindwire.go` | the self-improvement loop: its prompt, batching, review status |
| `events.go` | live event streams (per run and global) |
| `scheduler.go` | reminders, backups, trimming of old raw output |
| `media.go` | attachments, transcription, Telegram file transfer |
| `telegram.go` | bot connection and token, long polling, allow-list, the live status message, pacing |
| `tgformat.go` | markdown to Telegram HTML, splitting long answers |
| `auth.go` | password hash, signed session cookie, sign-in routes, lock after wrong attempts |
| `web.go` | JSON API, server-sent events, request guard, health, statistics, OpenAI-compatible API |
| `web/` | the page: `index.html`, `app.js` (Alpine.js), `graph.js` (canvas graph), `charts.js` (SVG charts), `style.css`, `login.html` |

The `web/` folder is embedded in the binary. There is no build step for the front end. Build with `sh build.sh` (or `sh build.sh plain`); check with `go vet ./...` and `go vet -tags "ladybug system_ladybug" .` (the second needs the flags the script sets).

### Life of a prompt

1. A channel calls `startRun`, which inserts the run and the user message and opens an event stream.
2. `execRun` takes the run lock (one agent run at a time), then calls `prepareInputs` (transcribe audio, list attachments) and `buildContext`.
3. `loop` calls the model with streaming, executes tool calls through `Execute`, saves every message, and repeats until the model answers without a tool call.
4. `finishRun` stores statistics, emits `done`, and signals mind-wire.
5. `mindwireLoop` waits for a quiet moment. `mindwireOnce` then takes a batch of unchecked memories and messages (marking them pending), runs the same `loop` with mind-wire's prompt and tools, then marks the batch done, or unchecked again if the run failed.

### Adding a tool

Think twice: every tool definition is sent with every model call, and most abilities are better added as a skill (a memory) that uses `bash`. If a tool is really needed, register it in `initTools` in `tools.go` and add its name to `agentTools` or `mindwireTools`:

```go
a.reg("my_tool", "What it does and when to use it.",
    `{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`,
    func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
        return strings.ToUpper(sArg(args, "text")), nil
    })
```

Returning an error marks the call as failed, which feeds statistics and tells mind-wire the run may be worth reading.

### Adding a channel

Call `a.Handle(channel, text, attachmentIDs...)` and deliver the returned answer. Use `a.files(runID, "out")` for files the agent sent. For live output, call `startRun` and `execRun` yourself and follow `run.stream`: `web.go` does this for the page and `tgProgress` in `telegram.go` does it for the Telegram status message. Instructions that apply to one channel only go into `buildContext`, as `telegramStyle` does.

### Changing the prompts

The built-in texts are `systemPrompt` in `agent.go` and `mindwirePrompt` in `mindwire.go`. They are read through `a.agentPrompt()` and `a.mindwirePrompt()`, which return the text saved in Settings when there is one.

### Live events

Each run has a replayable stream at `GET /api/run/{id}/events`: `run_start`, `status`, `prompt`, `context`, `step`, `thinking`, `delta`, `tool_start`, `tool_end`, `file`, `done`, and for a mind-wire run `batch` (what it is reading). A global low-volume feed at `GET /api/events` repeats `run_start`, `context`, `tool_end` and `done` for every run and adds `node`, `edge`, `review`, `schedule` and `reembed`. Emit with `r.emit(a, Event{...})` or `a.hub.publish(Event{...})`.

### HTTP API

| Area | Endpoints |
|---|---|
| Chat | `POST /api/chat`, `GET /api/history`, `POST /api/conversation` (`action`: `clear` or `new`), `POST /api/upload`, `GET /api/file/{id}`, `POST /api/run/{id}/stop`, `POST /api/say` (an answer as mp3) |
| Shell commands | `GET /api/terminals`, `POST /api/terminals/{id}/stop` |
| Runs and statistics | `GET /api/runs`, `GET /api/run/{id}`, `GET /api/run/{id}/raw`, `GET /api/run/{id}/memory`, `GET /api/run/{id}/events`, `GET /api/events`, `GET /api/mindwire`, `GET /api/stats`, `GET /api/health` |
| Memory | `GET /api/memory?q=`, `GET /api/graph`, `GET /api/graph/query?q=` (one read-only Cypher statement, text result), `GET /api/node/{id}`, `POST /api/node`, `POST /api/node/{id}` |
| Schedule and backups | `GET /api/schedules`, `POST /api/schedule`, `POST /api/schedule/{id}`, `GET /api/backups`, `POST /api/backup` |
| Settings | `GET /api/settings`, `POST /api/settings`, `GET /api/prompts`, `POST /api/prompts`, `POST /api/telegram` (`action`: `token`, `token_remove`, `add`, `approve`, `remove`) |
| Providers and models | `GET /api/setup`, `POST /api/setup`, `POST /api/role`, `POST /api/models`, `POST /api/image`, `POST /api/speech`, `GET /api/credits` |
| Sign-in | `GET /api/auth`, `POST /api/login`, `POST /api/logout`, `POST /api/password` |
| OpenAI-compatible | `GET /v1/models`, `POST /v1/chat/completions` |

`POST` bodies are JSON (`/api/upload` is a form). With a password set, every route except `/api/auth`, `/api/login`, `/login.html` and `/style.css` needs the session cookie or the password as a bearer token.

### Database changes

Add new tables to `schema` in `db.go` with `IF NOT EXISTS`. For a new column on an existing table, add an `ALTER TABLE` line after the schema is applied; its error is ignored when the column already exists.

### The graph index

`Memory` in `memory.go` is the only writer of the graph. After each SQLite write it calls `mirror(id)` or `mirrorEdge(src, dst, rel)` in `graph.go`, which read the current row and make the index copy equal to it; because they always copy the current state, calls can repeat or arrive in any order. `graphStart` compares SQLite with the index at start (`graphDiff`: a signature of version and vector size per node, and the set of connections) and applies the difference. `graphRebuild` starts the index from nothing after all vectors were re-made.

Search (`Search`, `topVec`) asks the index for the nearest vectors when it is ready (`graphOn`), and otherwise scans the vectors itself; an error from the index also falls back to the scan. Keyword hits outside the nearest vectors are scored from their own stored vectors, so both paths rank the same.

Cypher from a model or from `GET /api/graph/query?q=` passes `checkCypher` (one statement, no writing or file-reading keywords) and then runs on a second connection inside a read-only transaction with a 15 second limit; at most 60 rows are returned as text, without vectors. Writes stay with `add_memory` and `update_memory` so that history and review status are kept.

Versions are pinned in `build.sh` and `go.mod`: LadybugDB library 0.23.0 with Go binding v0.17.0. The vector add-on only exists for some library versions (0.20.0 and 0.23.0 at the time of writing), so check `extension.ladybugdb.com/v<version>/` before changing `VER`. To use another graph engine, implement `GraphIndex` in a new file behind its own build tag and set `openGraph`.

### Known limits

- One agent run at a time; further prompts queue.
- A run interrupted by a restart is marked `interrupted` and is not resumed.
- Without the graph index, vector search is a linear scan held in memory: fine for tens of thousands of nodes, not for millions. With it, tested to 6,000 memories in this code and 20,000 in a separate trial of the engine; a first build of a very large memory takes minutes.
- The graph index build is tested on Windows only. The Linux and Mac parts of `build.sh` are written from the LadybugDB release layout and not yet run.
- On Windows the build with the graph index is four files: the exe, `lbug_shared.dll` and the two OpenSSL DLLs it needs.
- Kind and status of every node are still held in RAM (a few bytes each), and keyword search is SQLite FTS5.
- The graph view draws the 500 most recently changed memories and the connections among them; the list and search reach all of them. The page fetches the graph only while it is on screen.
- At each start the comparison with the graph index reads every node's signature and every connection into RAM for a moment.
- Telegram albums arrive as separate messages, one run each.
- Days in statistics are counted in UTC.
- Sign-in has one user and one password; there are no accounts or roles.
- Tests cover the newer parts (track record, kinds, rules, cut-off answers, mind-wire giving way, the sign-in lock); the rest has none yet.
- Shutting down on Ctrl+C and ending a command's child processes are not covered by tests, and the Linux side of both has been compiled but not run.
