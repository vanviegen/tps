import A from 'aberdeen';
import * as S from 'staffa';
import { crown, headphones, phoneOff, rotateCcw, sendHorizontal } from 'staffa/icons.js';
import { drawBoard } from './board.ts';
import { drawChat } from './chat.ts';
import { watch } from './conn.ts';
import { dictateButton } from './dictate.ts';
import { drawSplit } from './split.ts';
import { addTask, drawMind, EFFORTS, modelOptions, modelsError, shimmer } from './task.ts';
import { $narrow, cmd, ELLIPSIS, projectHost, projectName } from './util.ts';
import { $drafts, $voice, startVoice, stopVoice } from './voice.ts';

/**
 * A project's chief (see daemon/chief.go): the conversation with it on the
 * left, spoken (see voice.ts) or typed, and on the right the project's board,
 * where the tasks it starts show up. A narrow window, a phone's out on a walk,
 * has the conversation alone: the board is on the project's page.
 */
export function drawChiefView(pid: string, $p: any, $c: any): void {
	A(() => watch(pid, 'chief'));
	const conversation = () => {
		drawHeader(pid, $p);
		drawChat(pid, 'chief', $c, () => drawSettings(pid, $c));
		drawComposer(pid, $c);
	};
	if ($narrow.on) A('div display:flex flex-direction:column gap:$3 flex:1 min-width:0 p:$3 overflow:hidden', conversation);
	else drawSplit(conversation, () => drawBoard(pid, () => void addTask(pid)));
}

/** The chief's name, and the conversation by voice: whether it is on, and where it is at. */
function drawHeader(pid: string, $p: any): void {
	A('div display:flex align-items:center gap:$2 min-width:0', () => {
		A('span display:inline-flex fg:$s-accent', () => crown({ size: '1.1em' }));
		A(`b min-width:0 ${ELLIPSIS} text=`, `Chief of ${projectName($p)}`);
		A('div flex:1');
		A(() => {
			const on = $voice.pid === pid;
			if (on) A(`small fg:$s-muted ${ELLIPSIS} text=`, $voice.hearing ? 'Hearing you'
				: $voice.transcribing ? 'Transcribing' : $voice.speaking ? 'Speaking' : 'Listening: end with “engage” to send, “exit” to hang up');
			const unable = projectHost(pid)?.openrouter ? '' : 'Talking needs speech transcribed, for which the host needs an OpenRouter management key: set one on the host’s page.';
			S.button({
				content: on ? 'Hang up' : 'Talk', icon: on ? phoneOff : headphones, attrs: on ? '.small .danger' : '.small',
				tooltip: unable || undefined, disabled: !!unable,
				click: () => on ? stopVoice() : void startVoice(pid),
			});
		});
	});
}

/** What the chief runs on, what it cost, and starting its conversation over. */
function drawSettings(pid: string, $c: any): void {
	A(() => drawMind('Model', modelsError(pid), {
		options: () => modelOptions(pid, $c),
		bind: {
			get value() { return $c.model || 'default'; },
			set value(model: string) { if (model) void cmd('setChief', { pid, model }); },
		},
	}, {
		options: EFFORTS,
		bind: {
			get value() { return $c.effort || 'default'; },
			set value(effort: string) { if (effort) void cmd('setChief', { pid, effort }); },
		},
	}));
	A('div display:flex align-items:center gap:$2', () => {
		A(`small flex:1 fg:$s-muted ${ELLIPSIS}`, () => A('text=', [
			$c.spent ? `$${$c.spent.toFixed(2)} spent` : '',
			$c.context ? `remembers ${Math.round($c.context.used / 1000)}k tokens, summed up past ${$c.context.limit / 1000}k` : '',
		].filter(Boolean).join(' · ')));
		S.button({
			content: 'Start over', icon: rotateCcw, attrs: '.small .neutral',
			tooltip: 'The chief forgets the conversation so far; the log stays.',
			click: async () => { if (await S.confirm('Have the chief forget the conversation so far?')) void cmd('chiefForget', { pid }); },
		});
	});
}

/** What to say to the chief, typed or dictated: the same text speech adds to (see $drafts). */
function drawComposer(pid: string, $c: any): void {
	if (A.peek($drafts, pid) === undefined) $drafts[pid] = '';
	const area = () => bar.querySelector('textarea') as HTMLTextAreaElement;
	const send = () => {
		const text = A.peek($drafts, pid).trim();
		if (!text) return;
		$drafts[pid] = '';
		void cmd('chiefSay', { pid, text });
	};
	const bar = A('div display:flex flex-direction:column gap:$2', () => {
		A(() => { if ($c.working) A(`small ${shimmer} align-self:flex-start text=`, 'Thinking'); });
		S.textarea({
			placeholder: 'Talk to the chief…', inputAttrs: 'max-height:40dvh',
			bind: A.ref($drafts, pid),
			suffix: () => {
				dictateButton(pid, area);
				A(() => S.iconButton({
					icon: sendHorizontal, ariaLabel: 'Send', key: 'mod+enter', attrs: 'w:2.2rem h:2.2rem font-size:1.1rem fg:$s-primary',
					disabled: !$drafts[pid].trim(), click: send,
				}));
			},
		});
	}) as HTMLElement;
	// Speech adds to the text from elsewhere: the field grows with it.
	A(() => {
		void $drafts[pid];
		requestAnimationFrame(() => area()?.dispatchEvent(new Event('input')));
	});
}
