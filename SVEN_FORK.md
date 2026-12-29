# Sven’s Crush fork

## Broad themes

In 2026 I spent a fair amount of time tinkering with Crush.  Some of this
tinkering has proven fruitful, making Crush meaningfully better for my use case.
At other times it's been a bit of a waste of time.  But the upstream maintainers
are *also* constantly tinkering with Crush, and that makes reconciling the fork
diffs with upstream a nontrivial project.

Happily, I've been able to retire chunks of my fork diff set almost as quickly
as I'm motivated to add new changes.  Sometimes retirements happened because
upstream independently implemented something close to what I was already doing
(as happened with prompt customization and sysadmin mode).  Other times,
upstream was actually willing to merge my PRs.

The diffs that still survive in the fork fit into a few broad categories:

### Windows support

A lot of my early Crush tweaks had to do with working better on Windows.  Today,
the biggest and most opinionated of these is the PowerShell tool.  It's a
large, expensive diff.  The idea is to make working directly with PowerShell
on Windows as easy for agents as working with Bash.

I doubt upstream wants to take on the complexity of a PowerShell tool — the
extra security surface is probably more trouble than it's worth.  Still, I might
be able to retire these diffs if the plugin system lets me build the same
full-featured tool without patching Crush.

The other nontrivial bit of Windows work is making sure Crush's editing tools
just "do the right thing" with line endings and text encoding.  There's still
some room for improvement on this front, I think.  The current generation of
agents will often reach for `sed` or `awk` in Bash instead of Crush's tools
and get themselves into predictable, easily avoidable messes with line endings.

### Prompt customizations

I care a lot about the system prompt that agents get.  Historically, Crush had
no good way to customize it, so I ended up maintaining a fork that let me
override it.  Recent builds from `upstream/main` let me customize prompts,
so I've opted to use those features rather than maintain a large diff.  I
still keep a few minor tweaks to the way Crush renders system prompt
templates.

I also have a bit of a philosophical difference with the Crush maintainers
about how best to write tool documentation.  I favor relatively verbose
descriptions that spell out relevant technical details and flag footguns
I've seen agents run into.  I try to avoid prescriptive language.  Crush
favors shorter descriptions with a lot of "bossy" language about how agents
should and shouldn't use the tools.  Thus as part of my prompt tuning I do
sometimes tweak Crush's tool docs.  `bash.md.tpl` is probably the biggest example.

My bias against bossy tool descriptions isn't just a matter of taste — it's
an evidence-based engineering principle.  I've seen conversations get derailed
because an agent is working very hard to figure out how to obey the letter of
an instruction that's clearly a poor fit for the task at hand.  Strong models
like rules-lawyering.  Give them a lot of rules to worry about and they'll
waste time discovering and then working through little satisfiability puzzles.

Better to explain in detail what can go wrong and trust the AI to use the
tool appropriately.  I pay more up front to load the tool docs into context,
but I also *save* time and money by avoiding a whole category of distractions.

### Skill semantics

At a high level, I feel like upstream Crush is "lazy" about handling skills.
Most APIs provide ways of signaling to the model that some content is special
or more important, either by changing the standard system message or by sending
extra messages with "system" priority.  However, the details vary by provider
and change as APIs evolve, which makes it hard to define a consistent,
universally compatible way of loading skills.

Upstream Crush punts on the problem by just treating skills as user messages.
That sidesteps the compatibility problem, but agents occasionally "forget"
important instructions in skills they've already loaded.

In my case, I don't really care about universal compatibility.  In any given
month, I'll have two or three models in my "active rotation."  I want the skill
system to work as well as it possibly can for those *specific models and APIs*.

Right now, a fairly simple rule works well for the three models I actually
use.  Crush sends skill content as a Fantasy `system` message.  For Fable
and Kimi, that becomes a `system` message in the Anthropic Messages API.
For Astra, it becomes a `developer` message in the OpenAI Responses API.

I freeze the opening system prompt for the duration of each session, then
append each skill to the conversation when it first becomes active.  Freezing
the prompt keeps Anthropic from invalidating reasoning blocks and lets other
models reuse the cached prefix.

### Session handling

#### Synthetic messages at the start of turns

There are a few cases where a model can easily be confused if something happens
between the end of its last turn and the start of the next one.  The two most
common cases are:

1. I've changed the active model, so an agent that was *told* by the system
   prompt that it was running Fable is now actually running Kimi.
2. I've been editing files or committing changes to the repo.  It may take a
   failed edit or two before the agent realizes it needs to run `git status`
   to figure out what's happened.

Crush itself can spot both kinds of changes and save the model some confusion
by inserting synthetic messages at the start of a new turn.

#### Session forks

Conversation forking is simple enough that, honestly, I'm confused that
upstream still doesn't seem to support it.  Why haven't they done this yet?
Every chat interface has it.  I'm confident they'll eventually do something
equivalent-ish.  If and when they do, I'll probably drop these diffs.

#### Better cost reporting

When I switch models or use subagents, the way Crush adds up session costs
can be confusing and sometimes just plain wrong.  I've tried to "fix" this in
the fork so that the numbers are both more honest and more accurate.  I imagine
upstream will get better at cost reporting eventually.  If and when they do,
I'll probably drop these diffs.

#### Searchable session history

Giving agents a way to look things up in earlier sessions is another
*must-have*.  Upstream already has hooks for integrating various sources of
project context.  However, before that system existed, I rolled a little
bespoke system and have been using it happily ever since.  My custom
`crush-archive` is "fine" for my use case, and I've yet to be convinced that
reworking all the data flows and tooling is worth the effort.

That said, there will probably come a time when I decide to retire my bespoke
session archive in favor of some newer, better, more widely used standard.
Whenever that happens, hopefully Crush will support whatever that new standard
is.

#### Quality-of-life tweaks

In perhaps the most blatant example of me tinkering with Crush just to tinker,
I've customized the font settings and tweaked a few details of the UI layout.

I know the Crush maintainers are working toward a full styling system.  If and
when that lands, I'd much rather use it than maintain fork patches just to get
my preferred font colors.

Some of the other tweaks, like showing the reasoning level in the sidebar
when upstream Crush would omit it, seemed like a good idea at the time.
They're probably only worth keeping if they're cheap and easy to maintain.

### Web research

Historically, Crush's web fetch tooling has been one of the most underwhelming
parts of the tool system.  It's a coding assistant first and a generic chatbot
second.  That's mostly fine with me, because I *mostly* use Crush for
programming.

However, in those moments when I do want help figuring out if I can get a
workable replacement for an IKEA screw at my local Canadian Tire, it's good to
have `fetch` and `agentic_fetch` tools that don't totally suck.

It helps to give agents the option of using the Brave API instead of forcing
them to go through DuckDuckGo (which is often rate-limited or awkward in
other ways).  It also helps if agents can view PDFs without having to roll
their own PDF parser in Python.

I've also modded `agentic_fetch` so I can configure it to call Sonnet with
Anthropic's built-in web tools.  That's a cheap, easy way to delegate all the
nuances of "agent-facing web browsing" to some other team.

Technically, the same customizations could work with other providers that
offer built-in web search.  I think DashScope has tried to offer a similar
service, but I've yet to get its endpoints working as well as my current
Sonnet setup.

### Image compression

I believe WebP is just a better format when working with LLM APIs, and I'm
comfortable being much pushier about that preference than upstream Crush is.

### Bug fixes / compatibility issues

My many customizations also expose failure cases or bugs in upstream Crush
that need patches of their own.  These patches tend to accumulate in the fork
diffs, and it's honestly difficult to figure out after a rebase whether a given
edge case still needs a patch.

### Tool customizations

There are a few standard Crush tools that I think are either too complex or not
complicated enough.

`Question` is one where I think upstream is getting way too complicated.
Freeform text in and out is ideal.

The various find/replace/search helpers are ones where I think upstream's
versions are often too simple -- the fact that agents still reach for `sed` when
they could be using an optimized, line-ending-compliant built-in tool suggests
to me that there are gaps in the search and replace tools offered to agents by
Crush itself.

### Project-only configuration

It's important to me that my Crush settings be *tracked in Git* and easy to
replicate on any machine where I use Crush.  Almost all my work happens in one
repo, so the easiest way to do that is to put my settings in the project's
`crush.json` and *force* Crush to ignore global configuration.

That's conceptually simple, but the diff can be awkwardly large.  And if the
goal is "one source of truth for all of my Crush settings," perhaps it would be
cleaner to keep that source of truth in the Crush fork itself rather than in
my project repos.

I'm willing to reconsider where these settings live, but I've yet to be
convinced that there's a better alternative worth migrating to.

## Commit map

I rebase frequently and don't fuss too much about whether each commit builds
and passes tests on its own.  Most of the commits fit under one of the themes
above.  Several session features share storage and transport code, though,
so they're not as cleanly separable as one might hope.

### Windows support

Bash and PowerShell share job handling.  The changes to timeouts and command
descriptions are under Tool customizations because they apply to both shells.

- `Expose Git for Windows utilities to Bash with native path guidance`
- `Run native PowerShell scripts alongside Bash on Windows`
- `Draw mintty pictures as colored text cells on Windows`
- `Preserve repository line endings when editing files`

### Prompt customizations

Upstream handles prompt file selection.  The fork adds support for
`{{include}}`, `.ModelFamily`, and `.ModelName`.

- `Render project prompts for the opening model and checkout`

### Skill semantics

Replay also depends on a patch in my Fantasy fork.

- `Deliver loaded skills as replayable system instructions`

### Session handling

- `Persist session metadata without overwriting generated titles`
- `Restore the model and effort selected for each conversation`

#### Session forks

- `Branch conversations at a chosen message and retitle the copy`

#### Synthetic messages at the start of turns

- `Tell agents when the model or checkout changes between turns`

#### Better cost reporting

- `Track measured usage by step and roll up delegated costs`

#### Searchable session history

- `Replicate session history across machines and recover failed syncs`
- `Let agents search and read archived conversations`

#### Quality-of-life tweaks

- `Keep secondary text legible and show the chosen reasoning effort`
- `Keep clipboard pastes usable across model and image capabilities`
- `Retry a failed turn without adding another user message`

### Web research

- `Use Brave and provider-native tools for web research`
- `Stop unproductive research loops and salvage partial answers`
- `Read PDFs as paged text and label extraction artifacts`

### Image compression

- `Fit screenshots into provider limits and retain image captions`

### Bug fixes / compatibility issues

- `Use Fantasy support for system instructions and silent tools`
- `Keep parallel tool replies in order when rebuilding history`
- `Replay independently signed reasoning blocks separately`
- `Warn when a session falls back to replay without prior reasoning`
- `Honor configured debug logging without delaying streamed output`
- `Limit repeated warnings when event subscribers fall behind`

### Tool customizations

- `Ask one free-form question and preserve the full exchange`
- `Search project files with context, case and glob filters`
- `Apply multi-file replacements as one reviewed operation`
- `Let agents query and edit structured JSON without shell quoting`
- `Keep agent scratch files outside the working tree`
- `Handle trailing newlines and reject empty edits clearly`
- `Let agents read larger text slices without clipping long lines`
- `Reject malformed task lists before saving them`
- `Give shell jobs explicit time limits and optional descriptions`

### Project-only configuration

- `Keep project settings portable by ignoring machine-wide config`
- `Resolve language servers and MCP paths for the current host`
- `Apply model-specific defaults to interactive and delegated work`
- `Route related model requests to the same prompt cache`
