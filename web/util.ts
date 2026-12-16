import A from 'aberdeen';
import * as route from 'aberdeen/route';
import * as S from 'staffa';
import { check, circle, copy, copyCheck, folderGit2, gitMerge, globe, hourglass, listTodo, monitor, rocket, scanEye, server, sparkles, user } from 'staffa/icons.js';
import { bot } from './bot.ts';
import { $state, send } from './conn.ts';

/**
 * The phases a task can be in. Review is a second agent reading the work over
 * before it is handed on. Muted, shown as Started, is Human with the task put
 * away: its work and conversation are kept, but it sits atop the Plan column,
 * out of the sidebar. Closed is Done without the merge: the task is over, but
 * its work is kept rather than landing on the branch.
 */
export const PHASES = ['plan', 'agent', 'review', 'human', 'muted', 'merging', 'merged', 'closed'] as const;
export type Phase = typeof PHASES[number];

/**
 * The columns of the board. Three phases have none of their own: Muted sits
 * in the Plan column, and Merging and Closed share the Done one — merging
 * is a moment on the way there, closing is arriving without it (see board.ts).
 */
export const COLUMNS: Phase[] = ['plan', 'agent', 'review', 'human', 'merged'];

export const PHASE_LABELS: Record<Phase, string> = {
	plan: 'Plan', agent: 'Agent', review: 'Review', human: 'Human', muted: 'Started', merging: 'Merging', merged: 'Done', closed: 'Not merged',
};

// Started and Not merged share an icon: each sits in a column of tasks with no
// work of their own, while it still holds work that is on no branch.
export const PHASE_ICONS: Record<Phase, typeof bot> = { plan: listTodo, agent: bot, review: scanEye, human: user, muted: folderGit2, merging: gitMerge, merged: check, closed: folderGit2 };

/**
 * Whether the task is one of TPS's own: a project's deploy, which runs by
 * itself (see jobs.go). Those are no cards on the board, and
 * are in the sidebar while they run or want something of the user.
 */
export function isJob($t: any): boolean {
	return !!$t.job;
}

const JOB_ICONS: Record<string, typeof bot> = { deploy: rocket };

/** Whether the task holds work that is not on the branch while its column's others hold none: Started, or Not merged. */
export function keepsWork($t: any): boolean {
	return $t.phase === 'muted' || $t.phase === 'closed';
}

/** Whether the task has a workspace right now: what the daemon says it sees on disk. */
export function hasWorkspace($t: any): boolean {
	return !!$t.worktree;
}

/** Whether the task is over: merged, or closed without merging. Nothing waits for it. */
export function isFinished($t: any): boolean {
	return $t.phase === 'merged' || $t.phase === 'closed';
}

/** Whether the task is a plan an agent asked for (see daemon/board.go) that the user has yet to open. */
export function requested($t: any): boolean {
	return !!$t.requested && $t.phase === 'plan';
}

/**
 * What the agent waits on the user for mid-turn, whatever the phase says, in a
 * few words: an ask (see daemon/ask.go), OpenRouter spending beyond the task's
 * budget (daemon/openrouter.go) or project settings (daemon/settings.go).
 */
export function askOf($t: any): string | undefined {
	if ($t.ask) return 'Asks you to have a look';
	if ($t.openrouterAsk) return 'Asks for OpenRouter budget';
	if ($t.suggestion) return 'Suggests project settings';
}

/** Whether the task is waiting for a human: the Human phase, or that with the task muted. */
export function waitsForHuman($t: any): boolean {
	return $t.phase === 'human' || $t.phase === 'muted';
}

/**
 * Whether merging is something to offer right now: the task is the user's,
 * its workspace holds work the agent calls ready by having written its commit
 * message, and there is a project to merge it into — which a scratch task has not.
 */
export function canMerge(pid: string, $t: any): boolean {
	return waitsForHuman($t) && hasWorkspace($t) && !!$t.commitMessage && !$state.projects[pid]?.scratch;
}

/** The branch the project's tasks start from and merge into. */
export function branchOf(pid: string): string {
	return $state.projects[pid]?.defaultBranch ?? 'main';
}

/** The host the project is on, as the state has it. */
export function projectHost(pid: string): any {
	return $state.hosts[$state.projects[pid]?.host];
}

/** What to call a project: its name, or for a host's scratch tasks, the host they are on. */
export function projectName($p: any): string {
	return $p.scratch ? `scratch at ${hostName($p.host)}` : $p.name ?? '';
}

/** A button that copies text to the clipboard, ticked for a moment after. */
export function drawCopyButton(text: string, tooltip: string): void {
	const $done = A.proxy(false);
	A(() => S.iconButton({
		icon: $done.value ? copyCheck : copy, tooltip, attrs: '.small fg:$s-muted',
		click: async () => {
			await navigator.clipboard.writeText(text);
			$done.value = true;
			setTimeout(() => { $done.value = false; }, 1500);
		},
	}));
}

/** Attrs for text that must stay on one line, cut off with an ellipsis. */
export const ELLIPSIS = 'white-space:nowrap overflow:hidden text-overflow:ellipsis';

/**
 * Whether the window is too narrow for the board's columns side by side, or
 * for VS Code beside the chat: a phone's, say. It then shows neither VS Code
 * nor the wide sidebar, and stacks the columns.
 */
const narrowQuery = matchMedia('(max-width: 900px)');
export const $narrow = A.proxy({ on: narrowQuery.matches });
narrowQuery.addEventListener('change', e => { $narrow.on = e.matches; });

/**
 * The accents a project may wear (the daemon hands a new project one of them
 * at random; the list here is the palette to change it from): hues that sit
 * well on the dark surfaces and apart from one another, so a colour tells
 * projects apart where a name would not fit.
 */
export const PROJECT_COLORS = [
	'#5b9cf5', '#9b7bf0', '#e07bd6', '#f06b8a', '#d9a441',
	'#c8d35a', '#7bd36f', '#45c4d6', '#f2d35b', '#b98a6a',
];

/** The project's accent colour: what its daemon gave it, or one from its name for a daemon that gives none. */
export function projectColor($p: any): string {
	const color = $p?.color;
	if (typeof color === 'string' && /^#[0-9a-f]{6}$/i.test(color)) return color;
	let hash = 0;
	for (const ch of $p?.name ?? '') hash = (hash * 31 + ch.charCodeAt(0)) >>> 0;
	return PROJECT_COLORS[hash % PROJECT_COLORS.length];
}

/** A line about something that wants attention (rich text, or drawn), with what to do about it beside it. */
export function drawStrip(color: string, text: string | (() => void), action?: () => void): void {
	A(`div.s-s.${color}.tonal p:$2 r:$s-radius-sm display:flex flex-wrap:wrap align-items:center gap:$2`, () => {
		// Whatever the server says may hold something unbreakable (an ssh
		// fingerprint): let it break rather than push what follows off the box.
		A('div flex:1 min-width:0 overflow-wrap:anywhere', typeof text === 'string' ? () => A('rich=', text) : text);
		action?.();
	});
}

// The one thing that says "this is going on right now", wherever it is said:
// a glyph breathing. Gentler than a turning one, which is what a task's icon
// needs — some of what it marks lasts a phase long, not the moment of an action.
A.insertGlobalCss({ '@keyframes pulse': { '50%': 'opacity:0.35' } });

/**
 * The attrs that make an icon say it: every glyph breathes, the robot included
 * — it types and thinks besides (see bot.ts), but the breath is what says it is
 * at work, so that no phase is marked by a colour of its own instead.
 */
export function busyAttrs(icon: typeof bot): string {
	return `${icon === bot ? '.tps-busy ' : ''}animation: pulse 1.6s ease-in-out infinite;`;
}

/**
 * Whether the task's phase icon is at work: claude running, and the phases
 * that move by themselves — the agent's own, the review reading the work over,
 * and the merge under way, which is what tells it apart from the tasks queued
 * behind it and the merged ones they sit above on the board.
 */
export function taskBusy($t: any): boolean {
	return !!$t.working || $t.phase === 'agent' || $t.phase === 'review' || ($t.phase === 'merging' && !$t.queued && !$t.heldBy);
}

/**
 * What a task in the merge phase is doing: merging, waiting its turn in the
 * queue, or held back by uncommitted changes in the project's checkout (see
 * daemon/queue.go).
 */
export function mergeText($t: any): string {
	if ($t.heldBy) return `Waiting: the project's checkout has uncommitted changes in ${$t.heldBy.join(', ')}`;
	return ($t.queued ? 'Queued for merge' : 'Merging') + ($t.skipTests ? ', skipping the test' : '');
}

/** What a project has beside its tasks: its base worktree and its chief. */
const PAGES = ['base', 'chief'];

/**
 * What the URL selects: a host, or a project and within it a task, its base
 * worktree or its chief (`tid` being `'base'` or `'chief'`, as for pathTo),
 * or neither. Everything on screen follows from this, so navigating is a link.
 */
export function selection(): { hid?: string; pid?: string; tid?: string } {
	const p = route.current.p;
	if (p[0] === 'h' && p[1]) return { hid: p[1] };
	if (p[0] !== 'p' || !p[1]) return {};
	return { pid: p[1], tid: p[2] === 't' ? p[3] : PAGES.includes(p[2]) ? p[2] : undefined };
}

/**
 * The path selecting a project, and in it a task — `'base'` for the base
 * worktree, `'chief'` for its chief. Task ids are numbers, so those names
 * cannot collide with one.
 */
export function pathTo(pid: string, tid?: string): string {
	return `/p/${pid}` + (tid && PAGES.includes(tid) ? `/${tid}` : tid ? `/t/${tid}` : '');
}

/** The path of a host's page. */
export function hostPath(hid: string): string {
	return `/h/${hid}`;
}

/** How many things wait for a human, as a pill. Nothing waiting draws nothing. */
export function drawBadge(count: number): void {
	if (!count) return;
	A('span.s-s.warning font-size:0.7em font-weight:700 line-height:1 ph:0.45em pv:0.25em r:1em flex-shrink:0',
		'text=', String(count));
}

/** A task set to wait for others: no agent works in it, and what is said to it is held back, until they are done. */
export function waits($t: any): boolean {
	return !!$t.waitFor?.length;
}

/**
 * Whether the task is a scheduled one (see schedule.go): it stays in Plan, in
 * a section of its own, and at its times starts a run that is a task of its own.
 */
export function isSchedule($t: any): boolean {
	return !!$t.schedule;
}

/** The days of the week by the daemon's index into a schedule's days, in the order a week is read. */
export const WEEKDAYS: [number, string][] = [[1, 'Mon'], [2, 'Tue'], [3, 'Wed'], [4, 'Thu'], [5, 'Fri'], [6, 'Sat'], [0, 'Sun']];

/** When a scheduled task runs, in a few words: "09:00, Mon Wed Fri". */
export function scheduleText($t: any): string {
	const { enabled, time, days } = $t.schedule;
	const on = WEEKDAYS.filter(([i]) => days[i]);
	if (!enabled || !on.length) return 'Disabled';
	return `${time}, ${on.length === 7 ? 'every day' : on.map(([, name]) => name).join(' ')}`;
}

/** The tasks `$t` waits for that are not there yet: existing tasks not yet done. */
export function waitingFor(pid: string, $t: any): string[] {
	const $tasks = $state.projects[pid]?.tasks ?? {};
	return ($t.waitFor ?? []).filter((d: string) => $tasks[d] && !isFinished($tasks[d]));
}

/** The icon a host goes by: this machine, or another one. */
export function hostIcon(hid: string): typeof monitor {
	return hid === 'local' ? monitor : server;
}

/** A host's name as shown to the user: the one given to it, or else its destination's. */
export function hostName(hid: string): string {
	return $state.hostNames?.[hid] || destName(hid);
}

/** The name a host goes by when none is given to it. */
export function destName(hid: string): string {
	return hid === 'local' ? 'localhost' : $state.hosts?.[hid]?.name ?? hid;
}

/**
 * A path on a host as you would type it there: with ~ for the home directory
 * of the user its daemon runs as; in full until the host has said where that is.
 */
export function shortDir(hid: string, dir: string): string {
	const home = $state.hosts?.[hid]?.home;
	if (!home || !dir) return dir ?? '';
	if (dir === home) return '~';
	return dir.startsWith(home + '/') ? '~' + dir.slice(home.length) : dir;
}

/**
 * What to call a task. A task gets its title when it leaves Plan (claude is
 * asked for one), so until then its description's first line stands in for it
 * — and a task with nothing written down yet is simply "New".
 */
export function taskTitle($t: any, fallback = 'New'): string {
	const title = ($t?.title ?? '').trim();
	if (title) return title;
	const [line] = ($t?.description ?? '').replace(/^[#\s]+/, '').split('\n');
	if (!line.trim()) return fallback;
	return line.length > 60 ? line.slice(0, 60) + '…' : line;
}

/** A task by name, for anywhere one task points at another. */
export function taskName(pid: string, tid: string): string {
	const $t = $state.projects[pid]?.tasks?.[tid];
	return !$t ? '(deleted)' : taskTitle($t);
}

/** A moment as the clock read it: "14:05". */
export function clockTime(ms: number): string {
	return new Date(ms).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
}

/** For a run of a scheduled task, what it is a run of and when it started: "Scheduled run of “Chores”, Nov 7, 09:00". */
export function runText(pid: string, $t: any): string | undefined {
	if (!$t.scheduled) return;
	const of = $state.projects[pid]?.tasks?.[$t.scheduled];
	const at = $t.runAt ? `, ${new Date($t.runAt).toLocaleDateString([], { month: 'short', day: 'numeric' })}, ${clockTime($t.runAt)}` : '';
	return `Scheduled run of ${of ? `“${taskTitle(of)}”` : 'a scheduled task since deleted'}${at}`;
}

/** When an agent parked on claude's usage limit goes back in: the clock, with the day if it is not today's. */
function limitTime(ms: number): string {
	const at = new Date(ms);
	return at.toDateString() === new Date().toDateString() ? clockTime(ms) : `${at.toLocaleDateString([], { month: 'short', day: 'numeric' })}, ${clockTime(ms)}`;
}

/** What the workspace is up to (or what the task waits for), as text plus a color role. */
export function taskActivity(pid: string, $t: any): { text: string; color: string } {
	if ($t.limitUntil) return { text: `Waits for claude's usage limit, back at ${limitTime($t.limitUntil)}`, color: 'warning' };
	const pending = waitingFor(pid, $t);
	if (pending.length) {
		const what = pending.length > 1 ? `${pending.length} tasks` : taskName(pid, pending[0]);
		return { text: `Waits for ${what}`, color: 'warning' };
	}
	switch ($t.status) {
		case 'building': return { text: 'Building the container image', color: 'warning' };
		case 'starting': return { text: 'Starting the container', color: 'warning' };
		case 'stopping': return { text: 'Shutting down', color: 'warning' };
		case 'up': return { text: 'Container up', color: 'success' };
		case 'error': return { text: `Workspace error${$t.statusDetail ? ': ' + $t.statusDetail : ''}`, color: 'danger' };
		default: return { text: 'Container down', color: 'muted' };
	}
}

/** Where the task stands, in one line: its phase, whether claude is on it, and what its workspace is doing. */
export function taskTip(pid: string, $t: any): string {
	if (requested($t)) return `Asked for by ${$t.requested}: look it over, and start it`;
	if (isJob($t)) return $t.phase === 'merging' ? 'Running' : $t.phase === 'human' ? 'Failed: see its log' : 'Idle';
	const phase = $t.phase === 'muted' ? 'Started: its work and conversation are kept. Pick it back up to carry on where it was left.'
		: $t.phase === 'closed' ? 'Not merged: this task was finished without merging. Its work is kept, off the branch, and comes back if the task is picked up again.'
		: $t.phase === 'merging' ? mergeText($t)
		: PHASE_LABELS[$t.phase as Phase] ?? $t.phase;
	return `${phase}${$t.working ? ', the agent is working' : ''} · ${taskActivity(pid, $t).text}`;
}

/**
 * The task at a glance: its phase as an icon — the robot while the agent has
 * the task, the merge icon while a merge runs, an hourglass while it waits
 * (for other tasks, or for claude's usage limit to reset) — colored
 * by the container status. A job wears its own icon whatever its phase, red
 * when it failed. A plan an agent asked for that the user has yet to open
 * outranks all of that: sparkles, glowing in the warning colour and breathing,
 * as the one thing to act on.
 *
 * `tip: false` is for where something around it already tells that story — the
 * collapsed sidebar, whose rows carry it themselves. `busy: false` keeps the
 * icon still where motion beside the navigation would be distraction rather
 * than news: the sidebar. `color` is for where the icon wears another ink —
 * the sidebar again, where it is the phase's — and gives way to the status
 * colour when the workspace is in trouble, which no ink is worth hiding.
 */
export function drawTaskIcon(pid: string, $t: any, { tip = true, busy = true, color }: { tip?: boolean; busy?: boolean; color?: string } = {}): void {
	A(() => {
		const activity = taskActivity(pid, $t);
		const asked = requested($t);
		const icon = asked ? sparkles : JOB_ICONS[$t.job] ?? (waits($t) || $t.limitUntil ? hourglass : PHASE_ICONS[$t.phase as Phase] ?? circle);
		// The phase's own icon throughout, breathing while something is going on
		// (see taskBusy). A spinner's glyph is for a spinner; this one does not turn.
		const alive = asked || (busy && taskBusy($t));
		const fg = asked ? '$s-warning' : isJob($t) && $t.phase === 'human' ? '$s-danger'
			: color && activity.color !== 'danger' ? color : `$s-${activity.color}`;
		A(`span display:inline-flex flex-shrink:0 fg:${fg}`, asked ? 'filter: drop-shadow(0 0 3px currentColor);' : '', () => {
			if (tip) S.addTooltip({ tip: () => A('text=', taskTip(pid, $t)) });
			icon({ size: '1.1em', attrs: alive ? busyAttrs(icon) : undefined });
		});
	});
}

/** "$0.42 / $2.00": what the task spent, and its budget if it has one. */
export function costText($t: any): string | undefined {
	if (!$t.spent && !$t.budget) return;
	return `$${($t.spent ?? 0).toFixed(2)}${$t.budget ? ` / $${$t.budget.toFixed(2)}` : ''}`;
}

/**
 * Lines added and removed by the task's work, as "+12 −3", where it changed
 * any; both in thousands, as "+12k −7k", once either passes 5000.
 */
export function drawLineCounts($t: any): void {
	A(() => {
		const changes: { a: number; d: number }[] | undefined = $t.changes;
		if (!changes?.length) return;
		let add = 0, del = 0;
		for (const c of changes) { add += c.a; del += c.d; }
		const n = add > 5000 || del > 5000 ? (v: number) => `${Math.round(v / 1000)}k` : String;
		A('small display:inline-block white-space:nowrap mr:$2', () => {
			A('span fg:$s-success text=', `+${n(add)} `);
			A('span fg:$s-danger text=', `−${n(del)}`);
			S.addTooltip({ tip: `${changes.length} file${changes.length === 1 ? '' : 's'} changed` });
		});
	});
}

/** A token count the way the log words it: 950, 9k, 34k, 1.2M. */
function tokenText(n: number): string {
	const round = (v: number) => v.toFixed(1).replace(/\.0$/, '');
	if (n >= 1e6) return `${round(n / 1e6)}M`;
	if (n >= 1e4) return `${Math.floor(n / 1e3)}k`;
	if (n >= 1e3) return `${round(n / 1e3)}k`;
	return String(n);
}

/** Past this much of its window, the agent is close enough to forgetting to say so. */
const CONTEXT_FULL = 0.9;

/** The colours the fixed parts of the window wear, in the order claude lists them. */
const PART_COLORS = ['#5b9cf5', '#9b7bf0', '#45c4d6', '#7bd36f', '#d9a441'];

/** One wedge of the context ring: how much of the window, in what colour, called what. */
interface ContextSlice { tokens: number; color: string; label: string }

/**
 * The agent's context window as wedges to draw: what the daemon measured it to
 * hold, the conversation last of all — the part that grows, and the part
 * compacting takes back, so the only one worth a colour that says so.
 * Undefined before the agent has run, there being nothing measured yet.
 */
export function contextSlices($t: any): { slices: ContextSlice[]; used: number; limit: number; full: boolean } | undefined {
	const ctx = $t.context;
	if (!ctx?.limit || !ctx.used) return;
	const full = ctx.used / ctx.limit >= CONTEXT_FULL;
	const parts: { name: string; tokens: number }[] = ctx.parts ?? [];
	const slices = parts.map((p, i) => ({
		tokens: p.tokens,
		label: p.name,
		color: i === parts.length - 1
			? (full ? 'var(--s-warning)' : 'var(--s-primary)')
			: PART_COLORS[i % PART_COLORS.length],
	}));
	return { slices, used: ctx.used, limit: ctx.limit, full };
}

/**
 * The window as a ring, a wedge per part, filling clockwise from twelve
 * o'clock; what is left of it is the faint track behind them. The conversation
 * is the wedge on the end, so it is the one seen growing — and the one seen
 * vanishing when claude compacts it away.
 */
export function drawContextRing($t: any, size = '1.1em'): void {
	A(() => {
		const ctx = contextSlices($t);
		if (!ctx) return;
		const r = 9;
		const arc = 2 * Math.PI * r;
		const ring = (len: number, from: number, stroke: string, opacity = 1) =>
			`<circle cx="12" cy="12" r="${r}" fill="none" stroke="${stroke}" stroke-opacity="${opacity}" stroke-width="4"`
			+ ` transform="rotate(-90 12 12)" stroke-dasharray="${len.toFixed(2)} ${(arc - len).toFixed(2)}"`
			+ ` stroke-dashoffset="${(-from).toFixed(2)}"/>`;
		let html = ring(arc, 0, 'currentColor', 0.2); // the room there is, all the way round
		let at = 0;
		for (const slice of ctx.slices) {
			const len = Math.min(arc - at, (slice.tokens / ctx.limit) * arc);
			if (len > 0) html += ring(len, at, slice.color);
			at += len;
		}
		const el = A('svg aria-hidden=true viewBox="0 0 24 24" fill=none', 'width=', size, 'height=', size) as SVGSVGElement;
		// Children of an <svg> have to be built in its own namespace, which is
		// what setting them as markup on the element itself does.
		el.innerHTML = html;
	});
}

/**
 * The ring in words: what fills the window, wedge by wedge, and what claude
 * does when it is full. Whoever shows this offers the compacting themselves.
 */
export function drawContextTip($t: any, action = ''): void {
	const ctx = contextSlices($t);
	if (!ctx) return;
	A('div display:flex flex-direction:column gap:$1 text-align:left', () => {
		A('text=', `The agent is holding ${tokenText(ctx.used)} of the ${tokenText(ctx.limit)} it has room for:`);
		for (const slice of ctx.slices) {
			if (slice.tokens <= 0) continue;
			A('div display:flex align-items:center gap:$2', () => {
				A(`span w:0.6em h:0.6em r:99em flex-shrink:0 bg:${slice.color}`);
				A('span flex:1 text=', slice.label);
				A('span text=', tokenText(slice.tokens));
			});
		}
		A('small text=', 'The agent sums the conversation up in a paragraph and forgets the rest when the window fills up.'
			+ (action ? ' ' + action : ''));
	});
}

/** Where a forwarded port of a task is reached from this browser. */
export function portUrl(p: { host: number }): string {
	return `http://${location.hostname}:${p.host}/`;
}

/** The text with its links to http://localhost:<port> leading to where those ports are forwarded. */
export function relayLinks($t: any, text: string): string {
	return text.replace(/http:\/\/localhost:(\d+)/g, (url, port) => {
		const p = ($t.ports ?? []).find((p: any) => String(p.port) === port);
		return p ? portUrl(p).slice(0, -1) : url;
	});
}

/** Open a forwarded port's page in a new tab. */
export function openPort(p: { host: number }): void {
	window.open(portUrl(p), '_blank');
}

/** A globe link per forwarded port that something inside the container answers HTTP on. */
export function drawLiveLink($t: any): void {
	A(() => {
		for (const p of $t.ports ?? []) {
			if (!p.live) continue;
			A('a display:inline-flex flex-shrink:0', 'href=', portUrl(p), 'target=_blank',
				'click=', (e: Event) => e.stopPropagation(),
				() => {
					S.addTooltip({ tip: `Open port ${p.port}, served by this task` });
					globe({ size: '1.1em' });
				});
		}
	});
}

/** Run a server command; on failure show a toast and return undefined. */
export async function cmd(name: string, args?: object): Promise<any> {
	try {
		return await send(name, args) ?? true;
	} catch (e) {
		const { message } = e as Error; // Go's errors start in lower case
		S.toast({ title: name, message: message.charAt(0).toUpperCase() + message.slice(1), type: 'danger', duration: 10_000 });
		return undefined;
	}
}

/** `fn`, run once calls to it have stopped coming for `ms`; `cancel` drops the one still waiting. */
export function debounce<T extends unknown[]>(ms: number, fn: (...args: T) => void): ((...args: T) => void) & { cancel: () => void } {
	let timer: ReturnType<typeof setTimeout>;
	return Object.assign((...args: T) => {
		clearTimeout(timer);
		timer = setTimeout(() => fn(...args), ms);
	}, { cancel: () => clearTimeout(timer) });
}

/** Two sort keys compared a part at a time, the first that differs deciding. */
export function compareKeys(a: (number | string)[], b: (number | string)[]): number {
	for (let i = 0; i < a.length; i++) {
		if (a[i] < b[i]) return -1;
		if (a[i] > b[i]) return 1;
	}
	return 0;
}

/**
 * Keep `el` scrolled to its bottom whenever what `track` reads changes, or `el`
 * itself is resized (by what sits beside it, such as the busy line under the
 * chat), unless the user scrolled up to read something.
 */
export function followBottom(el: HTMLElement, track: () => void): void {
	let stick = true;
	el.addEventListener('scroll', () => {
		stick = el.scrollHeight - el.scrollTop - el.clientHeight < 60;
	});
	const toBottom = () => { if (stick) el.scrollTop = el.scrollHeight; };
	const resizes = new ResizeObserver(toBottom);
	resizes.observe(el);
	A.clean(() => resizes.disconnect());
	A(() => {
		track();
		requestAnimationFrame(toBottom);
	});
}

/**
 * Where a task sits among its peers: most recently moved first, so what just
 * happened is on top of its column. Tasks from before phase changes were
 * timestamped have no `phaseAt` and settle at the bottom, newest tid first.
 */
export function phaseOrder($t: any, tid: string): number[] {
	return [-($t.phaseAt ?? 0), -(Number(tid) || 0)]; // a job's tid is no number (see isJob)
}

