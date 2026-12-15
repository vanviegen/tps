import A from 'aberdeen';
import * as S from 'staffa';
import { mic, square } from 'staffa/icons.js';
import { base64, insertText } from './attach.ts';
import { cmd, projectHost } from './util.ts';

/**
 * The microphone in a composer's corner: a click records, the next one stops,
 * and what was said is put in where the cursor is. The daemon of the project's
 * host has OpenRouter transcribe the recording (see daemon/dictation.go), so
 * the button is there where that host has an OpenRouter management key.
 */
export function dictateButton(pid: string, area: () => HTMLTextAreaElement): void {
	const $rec = A.proxy({ on: false });
	let stop: (() => Promise<void>) | undefined;
	let gone = false;
	A.clean(() => { gone = true; void stop?.(); }); // the composer gone mid-recording: let go of the microphone
	const start = async () => {
		let stream: MediaStream;
		try {
			stream = await navigator.mediaDevices.getUserMedia({ audio: true });
		} catch (e) {
			S.toast({ title: 'Dictation', message: (e as Error).message, type: 'danger' });
			return;
		}
		const recorder = new MediaRecorder(stream);
		const chunks: Blob[] = [];
		recorder.ondataavailable = e => chunks.push(e.data);
		const stopped = new Promise(resolve => { recorder.onstop = resolve; });
		stop = async () => {
			stop = undefined;
			recorder.stop();
			stream.getTracks().forEach(track => track.stop());
			await stopped;
			if (gone) return;
			const audio = new Blob(chunks, { type: recorder.mimeType });
			const format = audio.type.split(/[/;]/)[1]; // audio/webm;codecs=opus → webm
			const text = await cmd('transcribe', { pid, audio: base64(await audio.arrayBuffer()), format });
			if (typeof text === 'string' && text) insertText(area(), text);
			$rec.on = false;
		};
		recorder.start();
		$rec.on = true;
	};
	A(() => {
		if (!projectHost(pid)?.openrouter) return;
		// The stop button stays, spinning, until the words are in.
		if ($rec.on) S.iconButton({ icon: square, tooltip: 'Stop dictating', attrs: 'fg:$s-danger', click: () => stop?.() });
		else S.iconButton({ icon: mic, tooltip: 'Dictate', attrs: 'fg:$s-muted', click: start });
	});
}
