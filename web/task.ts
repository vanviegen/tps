import A from 'aberdeen';
import * as route from 'aberdeen/route';
import * as S from 'staffa';
import { arrowDownToLine, check, circleSlash, circleStop, flaskConical, flaskConicalOff, folderGit2, gitMerge, menu, plus, refreshCw, rocket, scanEye, sendHorizontal, settings, trash2, user } from 'staffa/icons.js';
import { acceptFiles, attachButton, drawRefs, removeRef, uploadFiles } from './attach.ts';
import { bot } from './bot.ts';
import { drawChat, drawMarkdown } from './chat.ts';
import { codeReady, drawCode } from './code.ts';
import { $state, chatLog, watch } from './conn.ts';
import { drawHostNotice } from './hosts.ts';
import { applyNotifyDefault, notifies, toggleNotifies } from './notify.ts';
import { sortedProjects } from './projects.ts';
import { drawLog, drawPortButtons, drawServiceButtons, hasServices, portItems, serviceItems } from './services.ts';
import { branchOf, canMerge, cmd, contextSlices, debounce, drawContextRing, drawContextTip, drawLineCounts, drawStrip, ELLIPSIS, hasWorkspace, hostName, isFinished, isJob, isSchedule, pathTo, projectHost, projectName, relayLinks, runText, selection, PHASE_ICONS, PHASE_LABELS, PHASES, taskActivity, taskBusy, taskName, taskTitle, waitingFor, waits, waitsForHuman, WEEKDAYS, type Phase } from './util.ts';

/**
 * Watch the task for as long as the calling scope lives: its chat streams, and
 * VS Code runs in its workspace — which a task in Plan gets by being watched.
 * Leaving one in Plan that nothing was ever written in throws it away (see
 * leavePlan in daemon/task.go).
 */
export function useTask(pid: string, tid: string): void {
	watch(pid, tid);
}

/**
 * The phases the task can be moved to; the one it is in is the disabled one.
 * The three ways a task ends are one entry — Done asks which of them is meant
 * (see doneDialog) — and putting a task away (Started) is one of the answers
 * Plan asks for (see planDialog).
 */
function phaseItems(pid: string, tid: string, $t: any): S.MenuEntry[] {
	const items: S.MenuEntry[] = (['plan', 'agent', 'review', 'human'] as Phase[]).map(phase => ({
		label: PHASE_LABELS[phase],
		icon: PHASE_ICONS[phase],
		// There is nothing to review until there is a workspace to review it in.
		disabled: phase === $t.phase || (phase === 'review' && !hasWorkspace($t)),
		attrs: phase === 'plan' ? 'fg:$s-danger' : '',
		click: () => void moveTask(pid, tid, $t, phase),
	}));
	items.push({
		label: 'Done…', icon: check,
		disabled: isFinished($t) || $t.phase === 'merging' || $t.afterMerge,
		click: () => void moveTask(pid, tid, $t, 'merged'),
	});
	return items;
}

/**
 * The task's whole menu, wherever it is opened: where it can go, and how it
 * ends — plus what is not a phase but belongs with them: starting a task that
 * waits for this one, what is for the human at the wheel, its settings, and
 * throwing it away; below those its services and its forwarded ports. A
 * scheduled task goes nowhere, and has nothing to wait for. A job is TPS's to
 * move (see isJob): what is left to do with it is look at what runs in it.
 */
export function taskMenuItems(pid: string, tid: string, $t: any): S.MenuEntry[] {
	const rebuild: S.MenuEntry = { label: 'Rebuild the container', icon: refreshCw, click: () => void cmd('reloadTask', { pid, tid }) };
	const items: S.MenuEntry[] = [];
	if (isJob($t)) items.push(rebuild);
	else {
		if (!isSchedule($t)) {
			items.push(...phaseItems(pid, tid, $t), ...mergeItems(pid, tid, $t), { separator: true },
				{ label: 'Create dependent task', icon: plus, disabled: isFinished($t), click: () => void addTask(pid, { waitFor: [tid] }) });
		}
		// Only while the task is yours: rebasing and rebuilding both move the
		// ground under a running agent, and both are for the human at the wheel.
		if (waitsForHuman($t)) {
			if ($t.behind) items.push({ label: `Rebase onto the latest ${branchOf(pid)} (${$t.behind} behind)`, icon: arrowDownToLine, click: () => rebaseTask(pid, tid, $t) });
			items.push(rebuild);
		}
		if ($state.projects[pid]?.scratch) items.push({ label: 'Turn into project…', icon: folderGit2, click: () => turnIntoProjectDialog(pid, tid) });
		items.push(
			{ label: 'Settings…', icon: settings, click: () => taskSettingsDialog(pid, tid, $t) },
			{ label: 'Delete…', icon: trash2, attrs: 'fg:$s-danger', click: () => void deleteTask(pid, tid, $t) },
		);
	}
	if (hasServices($t)) items.push({ separator: true }, ...serviceItems(pid, tid, $t));
	if ($t.ports?.length) items.push({ separator: true }, ...portItems($t));
	return items;
}

/**
 * For a task queued for merge or merging: where the project has a test, the
 * toggle that has the merge skip it — one turned on while the test runs
 * stops it, and the merge lands — and where it deploys, the one that has the
 * merge deploy.
 */
function mergeItems(pid: string, tid: string, $t: any): S.MenuEntry[] {
	if ($t.phase !== 'merging') return [];
	const $p = $state.projects[pid];
	const items: S.MenuEntry[] = [];
	if ($p?.test) {
		const skip = !$t.skipTests;
		items.push({ label: skip ? 'Skip the test' : 'Run the test', icon: skip ? flaskConicalOff : flaskConical, click: () => void cmd('updateTask', { pid, tid, skipTests: skip }) });
	}
	if ($p?.deploy?.declared) {
		const deploy = $t.onMerge !== 'deploy';
		items.push({ label: deploy ? 'Deploy on merge' : 'Don’t deploy on merge', icon: deploy ? rocket : circleSlash, click: () => void cmd('updateTask', { pid, tid, onMerge: deploy ? 'deploy' : 'none' }) });
	}
	return items;
}

/**
 * Move a task to a phase, confirming when that discards work or overtakes a
 * wait, and asking how it should end when it ends. Every way a task is put
 * somewhere by hand goes through here, so the questions are asked once and
 * for all of them; the answer says whether the move was made, for callers
 * with something to do after it.
 */
export async function moveTask(pid: string, tid: string, $t: any, phase: string): Promise<boolean> {
	if (phase === 'plan' && $t.phase !== 'plan') {
		const meant = await planDialog($t);
		if (!meant) return false;
		phase = meant;
	}
	if (phase === $t.phase) return false;
	if (phase === 'merged' || phase === 'closed' || phase === 'merging') {
		if ($t.phase === 'merging' || isFinished($t) || $t.afterMerge) return false; // it is on its way there (Merging) or already there
		// Nothing changed since the task branched off: nothing to merge or to
		// keep, so it simply ends, without asking. Only a count the daemon made
		// says so. It is merged, which commits nothing, unless asked to end
		// unmerged or it is still in Plan. A task that cannot be merged — no
		// workspace yet, or a scratch task — has no choice to ask about: it is
		// closed.
		const mergeable = hasWorkspace($t) && !$state.projects[pid]?.scratch;
		if (mergeable && $t.changes?.length !== 0) {
			doneDialog(pid, tid, $t);
			return false;
		}
		finish(pid, tid, !mergeable || phase === 'closed' || $t.phase === 'plan' ? 'closed' : 'merged');
		return true;
	}
	if (phase === 'agent' && !(await confirmOvertake(pid, $t))) return false;
	void cmd('moveTask', { pid, tid, phase }).then(to => follow(pid, tid, to));
	return true;
}

/**
 * Goes along to the task the daemon answers it acted on, where that is another
 * — the follow-up a merged task is picked up in (see followUp in
 * daemon/mark.go) — and the one it was asked of is the one open.
 */
function follow(pid: string, tid: string, to: unknown): void {
	if (typeof to === 'string' && to !== tid) leaveTask(pid, tid, to);
}

/** Off the task, where it is the one open: to task `to` of the same project, or to the project's board. */
function leaveTask(pid: string, tid: string, to?: string): void {
	const shown = A.peek(selection);
	if (shown.pid === pid && shown.tid === tid) void route.go(pathTo(pid, to));
}

/**
 * Deploy the project once the user says so: the tip of its branch, or the
 * branch up to one of its commits, which deploys what came before it and
 * takes back what came after. The question says which commits those are —
 * by their task where they are one's.
 */
export async function deployProject(pid: string, commit?: string): Promise<void> {
	const $p = $state.projects[pid] ?? {};
	const commits: { sha: string; subject: string; tid?: string }[] = $p.commits ?? [];
	const place = (sha: string) => { const i = commits.findIndex(c => c.sha === sha); return i < 0 ? commits.length : i; };
	const at = place($p.deploy?.at), to = commit ? place(commit) : 0;
	const name = (c: { subject: string; tid?: string }) => `“${c.tid && $p.tasks?.[c.tid] ? taskTitle($p.tasks[c.tid]) : c.subject}”`;
	const names = (list: typeof commits) => list.length > 6 ? `${list.slice(0, 5).map(name).join(', ')} and ${list.length - 5} more` : list.map(name).join(', ');
	const goes = commits.slice(to, at), back = commits.slice(at, to);
	const what = [goes.length && `deploys ${names(goes)}`, back.length && `takes back ${names(back)}`].filter(Boolean).join(', and ');
	const where = commit ? `up to ${name(commits[to] ?? { subject: commit.slice(0, 10) })}` : `at the tip of ${branchOf(pid)}`;
	const that = commit && goes.length === 1 && !back.length ? '' : ` That ${what || 'deploys it again as it is'}.`; // not the one `where` names already
	if (await S.confirm(`Deploy ${projectName($p)} ${where}?${that} The Deploy task in the sidebar shows how it goes.`)) void cmd('deploy', { pid, commit });
}

/** What every question about a task with the agent at work in it adds. */
const STILL_WORKING = 'The agent is still working; it is stopped first.';

/**
 * Where a task sent back to Plan leaves its work: discarded, or kept, the task
 * waiting at the top of the Plan column as Started until it is taken up again.
 * Resolves to the phase meant, or to nothing when the task is to stay where it
 * is.
 */
async function planDialog($t: any): Promise<Phase | undefined> {
	let meant: Phase | undefined;
	await S.dialog({ header: 'Move this task back to Plan', attrs: 'w:34rem', content: close => {
		const pick = (phase: Phase) => { meant = phase; close(); };
		A('p mt:0 #Keep the work and the conversation, so you can pick up the task later.');
		A('p #Or discard all of it: the workspace, the conversation and any unmerged changes.');
		if ($t.working) A('p text=', STILL_WORKING);
		S.buttonGroup({ layout: 'spaced', attrs: 'align-self:flex-end', content: () => {
			S.button({ content: 'Cancel', attrs: '.neutral', click: close });
			S.button({ content: 'Discard', icon: trash2, attrs: '.danger .outlined', click: () => pick('plan') });
			S.button({ content: 'Keep', icon: PHASE_ICONS.muted, click: () => pick('muted') });
		}});
	}});
	return meant;
}

/**
 * End the task, merged or not. Whoever was looking at it lands on the
 * project's board.
 */
function finish(pid: string, tid: string, phase: 'merged' | 'closed'): void {
	void cmd('moveTask', { pid, tid, phase });
	leaveTask(pid, tid);
}

/**
 * A task that waits for others, handed to the agent by hand: it was going to
 * wait for them and go on in a workspace with their merged work in it, so
 * getting ahead of that is worth a question. Once they are all done (or gone)
 * there is nothing to overtake and nothing is asked.
 */
async function confirmOvertake(pid: string, $t: any): Promise<boolean> {
	const pending = A.peek(() => waitingFor(pid, $t));
	if (!pending.length) return true;
	const names = A.peek(() => pending.map(d => `"${taskName(pid, d)}"`));
	const list = names.length > 1 ? `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}` : names[0];
	return S.confirm(`This task waits for ${list}, ${names.length > 1 ? 'which are not done yet' : 'which is not done yet'}. `
		+ `Send it to the agent now, without waiting? Its workspace will not have their work in it.`);
}

/**
 * Bring the workspace onto the latest main branch, without merging anything
 * into it. It is the front half of a merge, and goes the same way: the branch
 * is merged into the task's steps, and the result left uncommitted on top of
 * it — with what does not merge cleanly sent to the agent to resolve.
 */
async function rebaseTask(pid: string, tid: string, $t: any): Promise<void> {
	const branch = A.peek(() => branchOf(pid));
	const busy = A.peek($t, 'working') ? ' ' + STILL_WORKING : '';
	if (!(await S.confirm(`Put this task's work onto the latest ${branch}? ${branch} is merged into the work — uncommitted `
		+ `changes and untracked files alike — so nothing is lost. What does not merge cleanly is left in the files with `
		+ `conflict markers, and the agent is sent in to resolve them.${busy}`))) return;
	void cmd('rebaseTask', { pid, tid });
}

/**
 * How a mergeable task ends, as one dialog with a tab per answer: merged onto
 * the branch — the usual one, and the one it opens on — or put away without
 * merging, its work kept off the branch. Which of the two is meant is worth
 * being sure of.
 */
function doneDialog(pid: string, tid: string, $t: any): void {
	const branch = A.peek(() => branchOf(pid));
	const $merge = A.proxy({ message: (A.peek($t, 'commitMessage') || A.peek($t, 'title') || '') as string, skipTests: false });
	void S.dialog({ header: 'Finish this task', attrs: 'w:44rem', content: close => {
		const drawMerge = (): void => {
			S.form({
				submit: () => {
					close();
					// The merge restarts a lot of machinery; the board is the nicer place to wait it out.
					leaveTask(pid, tid);
					void cmd('mergeTask', { pid, tid, message: $merge.message, skipTests: $merge.skipTests });
				},
				content: () => {
					A(() => { if ($t.working) drawStrip('warning', STILL_WORKING); });
					S.textarea({
						label: 'Commit message', help: `The whole working tree becomes one commit on ${branch}, and the task's workspace is cleaned up.`,
						rows: 12, autoGrow: false, inputAttrs: 'font-family:monospace', bind: A.ref($merge, 'message'),
					});
					A(() => {
						if (!$state.projects[pid]?.test) return;
						S.checkbox({ label: 'Skip tests', help: 'The work lands without the project’s test being run on it.', bind: A.ref($merge, 'skipTests') });
					});
				},
				actions: () => S.button({ content: 'Merge', icon: gitMerge, type: 'submit' }),
			});
		};
		const drawDontMerge = (): void => {
			S.form({
				submit: () => { close(); finish(pid, tid, 'closed'); },
				content: () => A('p m:0 text=', `The task ends as it stands: its work is kept, off ${branch}, and its workspace is removed. Nothing else will see the work — but for as long as the task is not deleted it can be picked up again, which puts the work back as it was, where it can still be merged.`),
				actions: () => S.button({ content: 'Finish without merging', icon: circleSlash, attrs: '.danger .outlined', type: 'submit' }),
			});
		};
		S.tabs({ contentAttrs: 'pt:$3', tabs: [
			{ id: 'merge', label: `Merge into ${branch}`, icon: gitMerge, content: drawMerge },
			{ id: 'closed', label: 'Don’t merge', icon: circleSlash, content: drawDontMerge },
		]});
	}});
}

/**
 * Start a task: no dialog, and no half-existing state either — the task is
 * created right away, in Plan and without a plan written, so the board and the
 * sidebar have it from the first moment. It goes by "New" until its plan's
 * first line names it (see taskTitle). `partial` sets what
 * differs from the project's defaults, such as the tasks it waits for.
 */
export async function addTask(pid: string, partial: object = {}): Promise<void> {
	// The server fills in the project's defaults. All but one, that is: ready
	// notifications are this browser's, so its own default is applied here
	// (see notify.ts).
	const created = await cmd('createTask', { pid, ...partial });
	if (!created) return;
	applyNotifyDefault(pid, created.tid as string);
	route.go(pathTo(pid, created.tid as string));
}

/**
 * Move a task in Plan to another project: its plan — what was held back for
 * the agent included — is written down there as a new task, and this one
 * deleted. The rest it gets from the new project's defaults — the tasks it
 * waited for are not that project's to wait for.
 */
async function changeProject(pid: string, tid: string, $t: any, to: string): Promise<void> {
	if (to === pid) return;
	const draft = A.peek(() => [$t.deferred, $t.description].filter(s => s?.trim()).join('\n\n'));
	const created = await cmd('createTask', { pid: to, draft });
	if (!created) return;
	applyNotifyDefault(to, created.tid as string);
	await cmd('deleteTask', { pid, tid });
	route.go(pathTo(to, created.tid as string));
}

/** What the review model and effort read as when the task has none of its own. */
const SAME = 'Same as agent';

/** The efforts claude takes, after its own default. */
const EFFORTS = ['default', 'low', 'medium', 'high', 'xhigh', 'max'];

/**
 * The models to choose from for one of the task's two model settings: what the
 * claude on the project's host offers, plus whatever the task is set to, so a
 * model that host no longer lists still shows.
 */
function modelOptions(pid: string, $t: any, field = 'model'): string[] {
	const host = projectHost(pid);
	const models = new Set<string>(host?.models ?? $state.models ?? []);
	if ($t[field]) models.add($t[field]);
	return [...models];
}

/** Why the list is the built-in one rather than what claude offers, if it is. */
function modelsError(pid: string): string {
	const host = projectHost(pid);
	if (!host?.modelsError) return '';
	return `claude on ${hostName($state.projects[pid].host)} could not be asked which models it offers, so this is the built-in list: ${host.modelsError}`;
}

/**
 * A model and its effort, side by side under one label, and under them why
 * the model list is the built-in one rather than claude's own, if it is.
 */
function drawMind(label: string, error: string, model: S.SelectOptions, effort: S.SelectOptions): void {
	A('div.s-field', () => {
		A('label text=', label);
		A('div display:flex gap:$2', () => {
			S.select({ ...model, attrs: 'flex:1 min-width:0' });
			S.select({ ...effort, attrs: 'w:11rem', inputAttrs: `title=Effort ${effort.inputAttrs ?? ''}` });
		});
		if (error) A('div.s-help text=', error);
	});
}

/**
 * Model, what the task waits for, budget, merge behaviour: everything about a
 * task except its phase and title. Changes go through `save`, which either
 * tells the server or (drawn on a project's defaults, which have no task to
 * wait for) sets what the next task there starts with.
 */
export function drawTaskFields(pid: string, tid: string | undefined, $t: any, save: (patch: object) => void): void {
	// The two models stand together, each with its effort beside it: a task is
	// often worth a different mind from the one that reads its work over.
	A(() => drawMind('Agent model', modelsError(pid), {
		options: () => modelOptions(pid, $t),
		bind: {
			get value() { return $t.model || 'default'; },
			set value(model: string) { if (model) save({ model }); },
		},
	}, {
		options: EFFORTS,
		bind: {
			get value() { return $t.effort || 'default'; },
			set value(effort: string) { if (effort) save({ effort }); },
		},
	}));
	// The reviewer's first options are no model or effort at all: it then runs
	// on whatever the agent does, which is what a task starts out with. That is
	// stored as nothing, and set in italics apart from the ones that name one.
	A(() => drawMind('Review model', modelsError(pid), {
		options: () => [SAME, ...modelOptions(pid, $t, 'reviewModel')],
		inputAttrs: $t.reviewModel ? undefined : 'font-style:italic',
		bind: {
			get value() { return $t.reviewModel || SAME; },
			set value(model: string) { if (model) save({ reviewModel: model === SAME ? '' : model }); },
		},
	}, {
		options: [SAME, ...EFFORTS],
		inputAttrs: $t.reviewEffort ? undefined : 'font-style:italic',
		bind: {
			get value() { return $t.reviewEffort || SAME; },
			set value(effort: string) { if (effort) save({ reviewEffort: effort === SAME ? '' : effort }); },
		},
	}));
	// Not for a task on its way out or put away, nor for a scheduled one: none
	// of them has an agent to hold back (see applyL in daemon/task.go).
	A(() => {
		if (!tid || isFinished($t) || isSchedule($t) || $t.phase === 'merging' || $t.phase === 'muted') return;
		S.autocomplete({
			label: () => tipped('Wait for', 'Until these are all done or deleted, no agent works on this task — one at work is stopped — and what you send is held back. '
				+ 'Then the task is brought onto the latest branch, with their work in it, and the agent goes on with what you sent.'),
			multi: true, allowCustom: false,
			placeholder: 'Tasks to wait for…',
			// The tasks it already waits for stay listed even when done, so their
			// chips read as names rather than as numbers. By phase, as the board
			// has them, then by name.
			options: () => {
				const after: string[] = $t.waitFor ?? [];
				const self = tid;
				const $tasks = $state.projects[pid]?.tasks ?? {};
				return Object.keys($tasks)
					.filter(o => o !== self && (after.includes(o) || !isFinished($tasks[o])))
					.map(o => ({ value: o, label: taskName(pid, o), phase: PHASES.indexOf($tasks[o].phase) }))
					.sort((a, b) => a.phase - b.phase || a.label.localeCompare(b.label));
			},
			bind: {
				get value() { return $t.waitFor ?? []; },
				set value(after: string[]) { save({ waitFor: [...after] }); },
			},
		});
	});
	const budget = (field: string, label: string, placeholder: string, tip: string) => S.textline({
		label: () => tipped(label, tip), type: 'number', inputAttrs: 'step=0.01', placeholder,
		value: A.peek($t, field) != null ? String(A.peek($t, field)) : '',
		input: debounce(600, (e: Event) => save({ [field]: (e.target as HTMLInputElement).value })),
	});
	budget('budget', 'Task budget limit (USD)', 'No limit', 'The task is parked for you when spending reaches it.');
	// Only where the host can make OpenRouter keys at all. The flag is derived
	// on its own, so the host's state changing does not redraw the field typed in.
	const $or = A.proxy({ on: false });
	A(() => { $or.on = !!projectHost(pid)?.openrouter; });
	A(() => {
		if (!$or.on) return;
		const granted = A.peek($t, 'openrouterGranted');
		budget('openrouterBudget', 'OpenRouter budget limit (USD)', 'None',
			'Separate from the task budget: what the agent may be handed in OpenRouter API keys without asking you.' + (granted ? ` $${granted.toFixed(2)} handed out so far.` : ''));
	});
	drawReadyFields($t, save, !!$state.projects[pid]?.scratch);
	// The odd one out: this setting is not the task's but this browser's, so it
	// goes nowhere near `save` (see notify.ts). Switching it on can be refused —
	// the browser may not allow notifications — and the box then says so by
	// going back to where it was.
	S.checkbox({
		label: () => tipped('Ready notifications', tid
			? 'A desktop notification when the task comes back to you. This browser only.'
			: 'On for the tasks made here from now on. This browser only.'),
		checked: A.peek(() => notifies(pid, tid)),
		change: async (e: Event) => {
			await toggleNotifies(pid, tid);
			(e.target as HTMLInputElement).checked = A.peek(() => notifies(pid, tid));
		},
	});
}

/**
 * What becomes of finished work: one question per moment where it can go more
 * than one way, each answered on its own, and each with the answer a task that
 * says nothing follows already filled in (the daemon's defaults, repeated
 * here). The two about the review are asked even where no review is set to
 * happen, because a review asked for by hand (the board's Review column) ends
 * the same way and follows the same answers. A scratch task has nothing to
 * merge into, so merging is no answer there, and what follows a merge no
 * question.
 */
function drawReadyFields($t: any, save: (patch: object) => void, scratch: boolean): void {
	drawChoiceField('On agent ready', {
		human: { icon: user, title: 'Assign it to me', tip: 'The task comes to you, with its work to look over yourself.' },
		review: { icon: scanEye, title: 'Have it reviewed', tip: 'A second agent reads the work over against what you asked for, and above all for size: what can be left out, and what the project already does elsewhere. It fixes the small and obvious itself, and either accepts the work or lists what to change.' },
		...scratch ? {} : { merge: { icon: gitMerge, title: 'Merge it', tip: 'The work is committed onto the project’s branch as it stands.' } },
	}, {
		get value() { return $t.onReady ?? 'review'; },
		set value(onReady: string) { if (onReady) save({ onReady }); },
	});
	drawChoiceField('On review feedback', {
		'0': { icon: user, title: 'Assign it to me', tip: 'What the review asks for comes to you, in the task’s message box.' },
		...Object.fromEntries([[1, 'once'], [2, 'twice'], [3, 'three times'], [10, 'ten times']].map(([n, times]) => [n, {
			text: `${n}×`, icon: bot, title: `Back to the agent, ${times}`,
			tip: 'The agent works through what the review asked for, and the work is reviewed again. What the last review still asks for comes to you, in the task’s message box.',
		}])),
	}, {
		get value() { return String($t.reviewLoops ?? 1); },
		set value(reviewLoops: string) { if (reviewLoops) save({ reviewLoops }); },
	});
	drawChoiceField('On review accept', {
		human: { icon: user, title: 'Assign it to me', tip: 'The task comes to you, reviewed and ready to merge.' },
		...scratch ? {} : { merge: { icon: gitMerge, title: 'Merge it', tip: 'The work is committed onto the project’s branch as soon as a review accepts it.' } },
	}, {
		get value() { return $t.onAccept ?? 'human'; },
		set value(onAccept: string) { if (onAccept) save({ onAccept }); },
	});
	if (scratch) return;
	drawChoiceField('On merge', {
		none: { icon: circleSlash, title: 'Nothing', tip: 'The merged work waits for you to deploy it, with the rocket in the Done column.' },
		deploy: { icon: rocket, title: 'Deploy it', tip: 'The project is deployed as soon as the work is merged, where Containerfile.dev says how (LABEL tps.deploy).' },
	}, {
		get value() { return $t.onMerge ?? 'none'; },
		set value(onMerge: string) { if (onMerge) save({ onMerge }); },
	});
}

/**
 * A field's label, saying what the field is about in its tooltip rather than
 * under it, and underlined in dots to show it has one.
 */
function tipped(label: string, tip: string): void {
	A(`span ${tipMark} text=`, label, () => S.addTooltip({ tip }));
}

const tipMark = A.insertCss('text-decoration: underline dotted $s-muted; text-underline-offset:0.25em; cursor:help;');

/**
 * One of the settings above: its choices side by side, answered in a single
 * click. Each says what it is in its tooltip — a name, and under it what it
 * comes down to — so the whole question takes one line.
 */
function drawChoiceField(label: string, choices: Record<string, { icon: typeof bot; text?: string; title: string; tip: string }>, bind: { value: string }): void {
	A('div.s-field', () => {
		A('label text=', label);
		S.buttonChooser({
			attrs: 'align-self:flex-start',
			options: Object.fromEntries(Object.entries(choices).map(([value, choice]) => [value, () => {
				S.addTooltip({ tip: () => {
					A('div text=', choice.title);
					A('div font-size:0.85em fg:$s-muted text=', choice.tip);
				} });
				if (choice.text) A('text=', choice.text);
				choice.icon();
			}])),
			bind,
		});
	});
}

/**
 * Throw a task away, after asking: everything it did that was never merged
 * goes with it. Whoever is showing it falls back to the board; the board
 * itself just loses a card.
 */
async function deleteTask(pid: string, tid: string, $t: any): Promise<void> {
	const busy = A.peek($t, 'working') ? ' ' + STILL_WORKING : '';
	const title = A.peek($t, 'title');
	if (!(await S.confirm(`Delete ${title ? `"${title}"` : 'this task'}? This removes the task, its workspace and its container; merged work stays merged.${busy}`))) return;
	if (await cmd('deleteTask', { pid, tid })) leaveTask(pid, tid);
}

/** Task settings behind a dialog, for wherever the top of the task's chat log is out of reach (see drawTaskSettings). */
function taskSettingsDialog(pid: string, tid: string, $t: any): void {
	void S.dialog({ header: 'Task settings', attrs: 'w:36rem', content: close => drawTaskSettings(pid, tid, $t, close) });
}

/**
 * A task's settings, in a dialog or at the top of its chat log. The title
 * leads, this being the only place one is ever typed by hand — claude writes
 * the first one as the task leaves Plan, and until then the plan's first line
 * stands in — which the field follows, while it is not being typed in. A task
 * still in Plan can move to another project as well.
 */
function drawTaskSettings(pid: string, tid: string, $t: any, close?: () => void): void {
	const save = (patch: object) => void cmd('updateTask', { pid, tid, ...patch });
	const field = A('div', () => S.textline({
		label: 'Title',
		value: A.peek($t, 'title') ?? '',
		input: debounce(600, (e: Event) => save({ title: (e.target as HTMLInputElement).value.trim() })),
	})) as HTMLElement;
	A(() => {
		const title = $t.title ?? '';
		const el = field.querySelector('input')!;
		if (document.activeElement !== el) el.value = title;
	});
	A(() => {
		if ($t.phase !== 'plan' || isSchedule($t)) return;
		S.select({
			label: 'Project', options: () => sortedProjects().map(([p, $p]) => ({ value: p, label: projectName($p) })),
			bind: {
				get value() { return pid; },
				set value(to: string) { close?.(); void changeProject(pid, tid, $t, to); },
			},
		});
	});
	if (A.peek(() => isSchedule($t))) drawScheduleFields($t, save);
	drawTaskFields(pid, tid, $t, save);
}

/** When a scheduled task runs, and what each run is sent off with. */
function drawScheduleFields($t: any, save: (patch: object) => void): void {
	const saveSchedule = (patch: object) => save({ schedule: patch });
	const checked = (e: Event) => (e.target as HTMLInputElement).checked;
	A(() => S.checkbox({ label: 'Enabled', checked: !!$t.schedule.enabled, change: e => saveSchedule({ enabled: checked(e) }) }));
	S.textline({
		label: 'Time of day', type: 'time', value: A.peek(() => $t.schedule.time),
		help: 'The host’s local time. Each run is a task of its own, titled after this one and the day.',
		change: (e: Event) => { const time = (e.target as HTMLInputElement).value; if (time) saveSchedule({ time }); },
	});
	A('div.s-field', () => {
		A('label #Days');
		A('div display:flex flex-wrap:wrap gap:$3', () => {
			const days: boolean[] = $t.schedule.days;
			for (const [day, name] of WEEKDAYS) S.checkbox({ label: name, checked: !!days[day],
				change: e => saveSchedule({ days: days.map((on, i) => i === day ? checked(e) : on) }) });
		});
	});
	A(() => S.checkbox({ label: 'Skip a run while the previous one is still at work', checked: !$t.schedule.parallel,
		change: e => saveSchedule({ parallel: !checked(e) }) }));
	S.textarea({
		label: 'Prompt', rows: 5, autoGrow: false, value: A.peek($t, 'description') ?? '',
		help: 'What each run’s agent is sent off with. Nobody watches a run: its agent is told so, and cannot ask you anything.',
		input: debounce(600, (e: Event) => save({ draft: (e.target as HTMLTextAreaElement).value })),
	});
}

/**
 * What sits above the log, on one line: the project, the task's title — in
 * full, with what it was asked, in its tooltip — and the lines its work
 * changed, both names giving way where room runs short (the title first); a
 * button per service running or recently ended and per port something listens
 * on; then the agent's context ring, the merge button while the work is ready
 * to merge, and the menu of everything else.
 */
function drawTaskHeader(pid: string, tid: string, $t: any): void {
	A('div display:flex align-items:center gap:0.4rem min-width:0', () => {
		A(`b min-width:0 max-width:40% ${ELLIPSIS} text=`, projectName($state.projects[pid] ?? {}));
		A(`span flex:1 min-width:0 ${ELLIPSIS} fg:$s-muted`, () => {
			A(() => A('text=', taskTitle($t)));
			// The title is left out where the description starts with it, as a
			// title drafted from the description does, cut short.
			S.addTooltip({ tip: () => {
				const title = taskTitle($t), description = ($t.description ?? '').trim();
				const lead = description.replace(/^[#\s]+/, '').startsWith(title.replace(/…$/, '')) ? '' : title;
				A('div white-space:pre-wrap max-width:32rem max-height:60vh overflow:hidden text=',
					[lead, runText(pid, $t), description].filter(Boolean).join('\n\n'));
			} });
		});
		drawLineCounts($t);
		drawServiceButtons(pid, tid, $t);
		drawPortButtons($t);
		// How full the agent's window is, and the button that empties it. Nothing
		// is measured before the agent has run. A finished task shows the window it
		// was left with, and compacting it picks the task back up (a merged one, in
		// a follow-up).
		A(() => {
			if (!contextSlices($t)) return;
			S.iconButton({
				icon: () => drawContextRing($t, '1.1rem'),
				ariaLabel: 'Compact the agent’s memory',
				attrs: 'fg:$s-muted',
				tooltip: () => drawContextTip($t, 'Click to have it do that now.'),
				click: () => void cmd('chat', { pid, tid, text: '/compact' }).then(to => follow(pid, tid, to)),
			});
		});
		A(() => {
			if (!canMerge(pid, $t)) return;
			S.iconButton({ icon: gitMerge, ariaLabel: 'Merge…', attrs: 'fg:$s-success', key: 'mod+shift+g',
				tooltip: 'The agent reports the work ready to merge', click: () => doneDialog(pid, tid, $t) });
		});
		S.iconButton({ icon: menu, ariaLabel: 'Task menu', tooltip: 'Everything to do with this task',
			click: (e: Event) => { S.showFloatingMenu({ anchor: e.currentTarget as HTMLElement, items: taskMenuItems(pid, tid, $t) }); } });
	});
}

/**
 * Make a scratch task the first task of a project of its own: a repository
 * made in the directory given, from the same empty commit the task grew from,
 * with the task moved into it — conversation and work and all, the work
 * unmerged.
 */
function turnIntoProjectDialog(pid: string, tid: string): void {
	const $form = A.proxy({ dir: '', name: '' });
	void S.dialog({ header: 'Turn into project', attrs: 'w:32rem', content: close => {
		S.form({
			submit: async () => {
				const result = await cmd('turnIntoProject', { pid, tid, dir: $form.dir.trim(), name: $form.name.trim() });
				if (!result) return;
				close();
				route.go(pathTo(result.pid, result.tid));
			},
			content: () => {
				A('p mt:0 #A new git repository is made in this directory, and this task becomes the first task of its project, its work unmerged.');
				S.textline({ label: 'Directory', placeholder: '~/projects/app', required: true, bind: A.ref($form, 'dir') });
				S.textline({ label: 'Name', help: 'What to call it in the list; the directory name by default.', bind: A.ref($form, 'name') });
			},
			actions: () => S.button({ content: 'Turn into project', icon: folderGit2, type: 'submit' }),
		});
	}});
}

/** The chat, what is worth acting on right now, and the input. */
export function drawAgent(pid: string, tid: string, $t: any): void {
	// The log, the notes and the composer are one drop target: a file let go
	// anywhere in the column is meant for the message being written.
	const area = () => zone.querySelector('textarea') as HTMLTextAreaElement;
	const zone = A('div display:flex flex-direction:column gap:$3 flex:1 min-width:0 min-height:0', () => {
		drawTaskHeader(pid, tid, $t);
		drawChat(pid, tid, $t, () => drawTaskSettings(pid, tid, $t));
		if (isJob($t)) return drawJobBar(pid, $t);
		A(() => {
			const branch = branchOf(pid);
			if ($t.afterMerge) {
				return drawStrip('success', `✔ Merged into ${branch}. The agent carries on, as it asked: what it changes `
					+ `becomes a task of its own, and without changes this one stays merged.`);
			}
			if ($t.phase === 'merged') {
				return drawStrip('success', `✔ Merged into ${branch}. Messaging the agent carries on in a follow-up task: the agent keeps `
					+ `everything it knows, gets a fresh clone of ${branch} to work in, and what it changes becomes a commit of its own.`);
			}
			if ($t.phase === 'closed') {
				// A scratch task had nothing to merge it into.
				if (!$state.projects[pid]?.scratch) drawStrip('warning', `⚠ Closed without merging: nothing of this task is on ${branch}${$t.changes?.length ? '; its work is kept' : ''}.`);
				return;
			}
			if (waitingFor(pid, $t).length) drawStrip('warning', `⏳ ${taskActivity(pid, $t).text}: what you send is held back for the agent until then.`);
			if ($t.phase === 'plan') return;
			if (!waitsForHuman($t)) return;
			// The last review's feedback is put in the message box, to send on as it
			// stands, to word differently, or to clear: what the reviewer asks for is
			// the user's to weigh, and saying it back to the agent is a message like
			// any other. A message half written wins (see offerDraftL in
			// daemon/task.go).
			if ($t.review) drawStrip('warning', '⚠ The automated review asks for changes; they are in the message box below, to send on, reword or clear');
		});
		// Asked mid-turn: the agent waits on the answer, whatever the phase says.
		A(() => {
			if (!$t.openrouterAsk) return;
			drawStrip('warning', `⚠ The agent asks for $${$t.openrouterAsk} more of OpenRouter spending, beyond the task’s OpenRouter budget`,
				() => S.button({ content: 'Answer…', attrs: '.small .warning', click: () => openRouterDialog(pid, tid, $t) }));
		});
		A(() => { if ($t.openrouterAsk) openRouterDialog(pid, tid, $t); });
		A(() => { if ($t.suggestion) drawSuggestion(pid, tid, $t.suggestion); });
		// An ask for a human (see daemon/ask.go), its buttons answering it.
		A(() => {
			const ask = $t.ask;
			if (!ask) return;
			drawStrip('primary', () => drawMarkdown(relayLinks($t, ask.text)), () => {
				if (!ask.buttons) return;
				A('div flex-basis:100% display:flex flex-wrap:wrap gap:$2', () => {
					for (const button of ask.buttons) S.button({ content: button, attrs: '.small', click: () => void cmd('answerAsk', { pid, tid, id: ask.id, button }) });
				});
			});
		});
		// A host that cannot run agents (claude wanting a sign-in, say) says so here too, with the way out.
		A(() => drawHostNotice($state.projects[pid]?.host));
		A(() => {
			if (!['building', 'starting', 'stopping', 'error'].includes($t.status)) return;
			const { text, color } = taskActivity(pid, $t);
			drawStrip(color, text);
		});
		// A scheduled task's prompt is one of its settings: there is no one to message.
		if (!A.peek(() => isSchedule($t))) drawInputBar(pid, tid, $t);
	}) as HTMLElement;
	acceptFiles(zone, area, files => uploadFiles(pid, tid, files));
}

/**
 * Project settings the agent suggests (see daemon/settings.go), as the lines of
 * the project's settings they take out and put in, to accept or reject.
 */
function drawSuggestion(pid: string, tid: string, suggestion: any): void {
	const mount = (m: any) => `${m.allTasks ? 'All tasks' : 'Deploy'}, ${m.write ? 'read/write' : 'read-only'}: ${m.path}`;
	const lines = (s: any) => [
		...s.name === undefined ? [] : [`Name: ${s.name}`],
		...s.color === undefined ? [] : [`Colour: ${s.color}`],
		...(s.mounts ?? []).map((m: any) => `Host file, ${mount(m)}`),
		...(s.seeds ?? []).map((path: string) => `Seed: ${path}`),
		...Object.entries(s.defaults ?? {}).map(([key, v]) => `Default ${key}: ${v ?? 'none'}`),
	];
	drawStrip('warning', '**The agent suggests a change to the project settings**', () => {
		A(() => {
			// What the suggestion replaces is the project's settings of the same kinds, as they are now.
			const $p = $state.projects[pid] ?? {};
			const current = (key: string, of: any) => key in suggestion ? of : undefined;
			const before = lines({
				name: current('name', $p.name), color: current('color', $p.color),
				mounts: current('mounts', $p.mounts), seeds: current('seeds', $p.seeds),
				defaults: Object.fromEntries(Object.keys(suggestion.defaults ?? {}).map(key => [key, $p.defaults?.[key]])),
			});
			const after = lines(suggestion);
			A('div flex-basis:100% font-family:monospace font-size:0.9em white-space:pre-wrap', () => {
				for (const line of before) if (!after.includes(line)) A('div fg:$s-danger text=', '− ' + line);
				for (const line of after) A(`div ${before.includes(line) ? 'fg:$s-muted' : 'fg:$s-success'} text=`, (before.includes(line) ? '  ' : '+ ') + line);
			});
		});
		A('div flex-basis:100% display:flex gap:$2', () => {
			S.button({ content: 'Accept', attrs: '.small', click: () => void cmd('answerSuggestion', { pid, tid, accept: true }) });
			S.button({ content: 'Reject', attrs: '.small .neutral', click: () => void cmd('answerSuggestion', { pid, tid, accept: false }) });
		});
	});
}

/**
 * Where a job's composer would be: what it is doing, and for the deploy, the
 * button that runs it again.
 */
function drawJobBar(pid: string, $t: any): void {
	A('div display:flex align-items:center gap:$2', () => {
		A(`span flex:1 fg:$s-muted ${ELLIPSIS}`, () => A('text=', $t.phase === 'merging' ? 'Running…'
			: 'Deploys the default branch, with the files the project settings name.'));
		A(() => {
			S.button({ content: 'Deploy', icon: rocket, attrs: '.small', disabled: $t.phase === 'merging', click: () => void deployProject(pid) });
		});
	});
}

// The tasks that have the dialog below on screen, so it is not stacked twice.
const asking = new Set<string>();

/**
 * An agent's request for OpenRouter spending that its task's OpenRouter budget
 * has no room for: raise the budget to make room, prefilled with what that
 * takes, or turn the request down. The agent waits for the answer.
 */
function openRouterDialog(pid: string, tid: string, $t: any): void {
	const key = `${pid}/${tid}`;
	if (asking.has(key)) return;
	asking.add(key);
	const { openrouterAsk: ask, openrouterGranted: granted = 0, openrouterBudget: budget = 0 } = A.peek(() => ({ ...$t }));
	const $form = A.proxy({ budget: String(Math.round((granted + ask) * 100) / 100) });
	void S.dialog({ header: 'OpenRouter request', attrs: 'w:32rem', content: close => {
		// Answered, here or elsewhere: nothing is left to decide.
		A(() => { if (!$t.openrouterAsk) close(); });
		S.form({
			submit: async () => { if (await cmd('grantOpenRouter', { pid, tid, budget: $form.budget })) close(); },
			content: () => {
				A('p m:0 text=', `The agent asks for its OpenRouter API key’s limit to be raised by $${ask}. This task’s OpenRouter budget is `
					+ `$${budget}, of which $${granted.toFixed(2)} has been handed out already, so the OpenRouter budget would need to be raised to grant it.`);
				S.textline({ label: 'OpenRouter budget limit (USD)', type: 'number', inputAttrs: 'step=0.01', bind: A.ref($form, 'budget') });
			},
			actions: () => {
				S.button({ content: 'Reject request', attrs: '.neutral', click: () => { void cmd('rejectOpenRouter', { pid, tid }); close(); } });
				S.button({ content: 'Change OpenRouter budget', icon: check, type: 'submit' });
			},
		});
	}}).then(() => asking.delete(key));
}

/**
 * What goes on in the task while it moves by itself (see taskBusy), in a
 * word, or nothing: the container coming up, the review, the merge's test or
 * the rest of the merge, or the agent — at a tool until its result is in, and
 * thinking otherwise. Waiting, for other tasks or for claude's usage limit, is
 * none of these.
 */
function busyText(pid: string, tid: string, $t: any): string | undefined {
	if (!taskBusy($t) || $t.limitUntil || waitingFor(pid, $t).length) return;
	if ($t.status === 'building' || $t.status === 'starting') return 'Initializing';
	if ($t.phase === 'review') return 'Reviewing';
	if ($t.testing) return 'Testing';
	if ($t.phase === 'merging' && !$t.working) return 'Merging';
	const last = chatLog(pid, tid).at(-1)?.at(-1);
	return last?.k === 'tool' && last.res === undefined ? 'Tooling' : 'Thinking';
}

// A light sweeping through the text, as through a line being written.
const shimmer = A.insertCss({
	'&': 'color: transparent; background: linear-gradient(90deg, $s-muted 40%, $s-text 50%, $s-muted 60%) 0 0 / 300% 100%; '
		+ 'background-clip: text; animation: tps-shimmer 2s linear infinite;',
});
A.insertGlobalCss({ '@keyframes tps-shimmer': { from: 'background-position: 100% 0', to: 'background-position: 0 0' } });

/**
 * Above the composer, where the eye waits for the agent: what goes on in the
 * task (see busyText), and for how long: since the last thing that happened
 * in it, the newest chat entry or the phase change, whichever is later.
 */
function drawBusyLine(pid: string, tid: string, $t: any): void {
	const $text = A.derive(() => busyText(pid, tid, $t));
	A(() => {
		const text = $text.value;
		if (!text) return;
		const $start = A.derive(() => Math.max($t.phaseAt ?? 0, chatLog(pid, tid).at(-1)?.at(-1)?.t ?? 0));
		const $now = A.proxy({ ms: Date.now() });
		const timer = setInterval(() => { $now.ms = Date.now(); }, 1000);
		A.clean(() => clearInterval(timer));
		A('small', () => {
			A(`span ${shimmer} text=`, text);
			A(() => A('text=', ` · ${Math.max(0, Math.floor(($now.ms - $start.value) / 1000))}s`));
		});
	});
}

function drawInputBar(pid: string, tid: string, $t: any): void {
	// What the field holds unsent is kept with the task (see setDraftL in
	// daemon/task.go): in Plan that is the plan, after it the next message.
	const plan = () => A.peek($t, 'phase') === 'plan';
	// What this field last stored. The task's copy coming back as that is an
	// echo; anything else was put there from elsewhere — a rewind, a review,
	// another dashboard — and takes the field, unless that has moved on since.
	let stored = A.peek(() => (plan() ? $t.description : $t.draft) ?? '');
	let planSent = false; // sent from Plan: the plan is the task's now, and no draft
	const store = debounce(600, (draft: string) => {
		stored = draft;
		void cmd('updateTask', { pid, tid, draft });
	});
	const $text = A.proxy({ value: stored });
	const area = () => bar.querySelector('textarea') as HTMLTextAreaElement;
	const fill = (text: string) => {
		const el = area();
		el.value = text;
		el.dispatchEvent(new Event('input')); // grow or shrink with it, and light the send button
	};
	const sendMsg = () => {
		const text = area().value.trim();
		if (!text) return;
		// Sent from Plan, the task leaves it — unless the message is held back.
		planSent = plan() && !A.peek(() => waits($t));
		fill('');
		store.cancel();
		stored = '';
		if (!plan()) void cmd('updateTask', { pid, tid, draft: '' });
		void cmd('chat', { pid, tid, text }).then(to => follow(pid, tid, to));
	};
	const bar = A('div display:flex flex-direction:column gap:$2', () => {
		drawBusyLine(pid, tid, $t);
		// The agent runs on the settings it started with (see kick in daemon/task.go).
		A(() => {
			if ($t.settingsPending) A('small color:$s-muted text=', 'Changed settings apply from the agent\'s next turn.');
		});
		drawRefs(pid, tid, () => $text.value, ref => removeRef(area(), ref));
		S.textarea({
			placeholder: 'Message the agent…', inputAttrs: 'max-height:40dvh',
			value: stored,
			// The field's own bottom-right corner, beside the caret: the paperclip
			// that attaches a file, and then send — stop instead while claude works
			// and there is nothing to send. An inset sizes what it holds
			// `.small`; sending is the one thing in the composer to aim at, so that
			// button takes its size back.
			suffix: () => {
				attachButton(area, files => uploadFiles(pid, tid, files));
				A(() => {
					const size = 'w:2.2rem h:2.2rem font-size:1.1rem ';
					if (!$text.value.trim() && $t.working) S.iconButton({ icon: circleStop, ariaLabel: 'Stop the agent', attrs: size + 'fg:$s-danger',
						click: () => void cmd('stopAgent', { pid, tid }) });
					else S.iconButton({ icon: sendHorizontal, ariaLabel: 'Send', key: 'mod+enter', attrs: size + 'fg:$s-primary',
						disabled: !$text.value.trim(), click: sendMsg });
				});
			},
			input: (e: Event) => {
				const text = (e.target as HTMLTextAreaElement).value;
				$text.value = text;
				store(text);
			},
		});
	}) as HTMLElement;
	A(() => {
		if ($t.phase !== 'plan') planSent = false; // a plan back in Plan (its workspace failed) is in the composer again
		const kept = ($t.phase === 'plan' ? (planSent ? '' : $t.description) : $t.draft) ?? '';
		if (kept.trim() === stored.trim() || A.peek($text, 'value') !== stored) return;
		stored = kept;
		fill(kept);
	});
}

/**
 * The right column for a task with a workspace: VS Code in its container,
 * once that is up and code-server runs in it — which the hold placed on
 * arrival (see useTask) asks the daemon for.
 */
export function drawTaskCode(pid: string, tid: string, $t: any, left: string): void {
	const key = `${pid}/${tid}`;
	A(() => {
		// code-server's remote authority is the Host header, which the proxy
		// passes on unchanged. A restarted code-server has a new start time,
		// and the frame is reloaded for it.
		if ($t.codePort) drawCode(key, `/code/${pid}/${tid}/?folder=/work`, `${$t.codePort}:${$t.codeStart}`, left);
	});
	// Beneath the frame, for as long as VS Code has not drawn itself in it.
	A(() => {
		if ($t.codePort && codeReady(key)) return;
		if ($t.status === 'error' || $t.codeError) {
			S.box({ contentAttrs: 'display:flex flex-direction:column align-items:flex-start', content: () => {
				A('p fg:$s-danger text=', $t.status === 'error' ? `Workspace error: ${$t.statusDetail || 'unknown'}` : `VS Code failed to start: ${$t.codeError}`);
				S.button({ content: 'Retry', click: () => void cmd('openTask', { pid, tid }) });
			}});
		} else {
			S.box({ attrs: 'max-height:100%', contentAttrs: 'display:flex flex-direction:column flex:1 min-height:0', content: () => {
				A('p m:0 text=', `${$t.status === 'up' ? 'Starting VS Code' : taskActivity(pid, $t).text}…`);
				drawLog(() => $t.buildLog || '');
			}});
		}
	});
}

/**
 * The right column for a parked task, which has nothing to open: one that
 * merged (its work being on the branch), one closed without merging or one
 * kept in Plan (its work kept beside it). Its workspace is gone either way,
 * and its conversation kept, so picking it back up — by a message to the
 * agent, or by hand here — clones the branch again, puts the kept work back if
 * there is any, and carries on; a merged one does that in a follow-up task.
 */
export function drawDonePanel(pid: string, tid: string, $t: any): void {
	const branch = branchOf(pid);
	const muted = $t.phase === 'muted';
	const scratch = !!$state.projects[pid]?.scratch;
	const unmerged = muted || $t.phase === 'closed';
	const n = $t.changes?.length;
	const kept = n
		? `Its work is kept, ${n} file${n === 1 ? '' : 's'}${muted || scratch ? '' : ` off ${branch}`}, and its conversation with it: pick it back up to have the work back as it was and carry on.`
		: `It had no work to keep; its conversation is kept. Pick it back up to ${muted ? 'carry on' : scratch ? 'carry on in an empty workspace' : `give it a fresh clone of ${branch} and carry on`}.`;
	S.box({ header: muted ? 'Kept in Plan' : scratch ? 'Closed' : unmerged ? 'Not merged' : `Merged into ${branch}`, contentAttrs: 'display:flex flex-direction:column align-items:flex-start gap:$2', content: () => {
		A('p m:0 text=', !unmerged
			? `This task's work is on ${branch}, and its workspace is gone. The conversation is kept: message the agent `
				+ `to carry on in a follow-up task, with a fresh clone of ${branch}, or take that on yourself.`
			: `${muted ? 'This task was put away for later.' : scratch ? 'This task was closed.' : 'This task was closed without merging.'} ${kept}`);
		A('div display:flex gap:$2 flex-wrap:wrap', () => {
			S.button({ content: 'Pick up as human', icon: user, attrs: '.small', click: () => void cmd('moveTask', { pid, tid, phase: 'human' }).then(to => follow(pid, tid, to)) });
			S.button({ content: 'Delete task…', icon: trash2, attrs: '.small .neutral', click: () => void deleteTask(pid, tid, $t) });
		});
	}});
}

