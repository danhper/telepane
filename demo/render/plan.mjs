// The edit: which stretches of the take play at which speed, and the captions,
// keys and camera moves on top. Everything hangs off the marks record.py left,
// so a new take needs no changes here.
export function makePlan(take) {
  const m = Object.fromEntries(take.marks.map(x => [x.name, x.t]));
  const segments = [];
  let v = 0;
  // cut(from, to, seconds): play that stretch in at most that many seconds.
  const cut = (r0, r1, seconds) => {
    const speed = Math.max(1, seconds ? Math.round((r1 - r0) / seconds * 10) / 10 : 1);
    const s = speed >= 3 ? Math.round(speed) : speed;
    segments.push({ v0: v, v1: v + (r1 - r0) / s, r0, r1, speed: s });
    v += (r1 - r0) / s;
  };
  cut(m.prompt1 - .6, m['prompt1-sent'] + .4, 3);
  cut(m['prompt1-sent'] + .4, m.edited, 5);
  cut(m.edited, m.edited + 2.5);
  cut(m['teleport-key'] - .3, m['teleport-enter']);
  cut(m['teleport-enter'], m.viewer + 3);
  cut(m.prompt2, m['prompt2-sent'] + .3, 3.4);
  cut(m['prompt2-sent'] + .3, m.uname, 3);
  cut(m.uname, m['lid-close'] + 1.8);
  // Claude Code's survey after the turn, which record.py dismisses, is cut out.
  const survey = take.desktop.find(([t, d]) => t > m['lid-close'] && t < m.finished && d.includes('Teach auto mode'));
  cut(m['lid-close'] + 1.8, survey ? survey[0] - .02 : m.finished, 6);
  cut(m.finished, m.finished + 2.5);
  cut(m['lid-open'], m.ls);
  cut(m.ls, m.split - .7);
  cut(m.split - .3, m.attached + 2.2);
  cut(m.local - .2, m.remote);
  cut(m.remote, m['remote-done'] + 3.5);
  // Video time of a recorded moment.
  const at = r => { for (const s of segments) if (r <= s.r1) return s.v0 + Math.max(0, r - s.r0) / s.speed; return v };
  const lidOpen = at(m['lid-open']) - .2, key = at(m['teleport-key']);
  return {
    segments, duration: v + 3.2, end: v, lidClose: at(m['lid-close']), lidOpen,
    captions: [
      { v: 0, title: 'Claude Code is editing a repo on your laptop' },
      { v: at(m.edited), title: 'You want it on your desktop instead', sub: 'conversation, uncommitted changes and all' },
      { v: at(m['teleport-enter']), title: 'Teleporting…', sub: 'files, git state and conversation' },
      { v: at(m.viewer), title: `Teleported in ${(m.viewer - m['teleport-enter']).toFixed(1)} seconds`, sub: 'the agent resumed on the Linux desktop, and your pane followed it' },
      { v: at(m.prompt2) + .2, title: 'Same pane, same conversation. Now running on Linux.', sub: 'type on the laptop, it runs on the desktop' },
      { v: at(m['lid-close']), title: 'Close the laptop. The agent keeps working.' },
      { v: lidOpen, title: 'Come back and pick it up where it is', sub: 'telepane lists the panes on all your machines' },
      { v: at(m.split), title: 'Open it in a split, next to a local shell' },
      { v: at(m.attached), title: 'Local and remote panes, side by side', sub: 'left: your Mac laptop · right: your Linux desktop' },
      { v: at(m.remote), title: 'One tmux window, two machines', sub: 'switch, split and resize them like any other pane' },
    ],
    keys: [
      { v: key, dur: 1.7, keys: ['Ctrl-B', 'T'] },
      { v: at(m['teleport-enter']) - .1, dur: 1.2, keys: ['Enter'] },
      { v: at(m.split) - .1, dur: 1.1, keys: ['Ctrl-B', '%'] },
      { v: at(m.local) - .1, dur: .9, keys: ['Ctrl-B', '←'] },
      { v: at(m.remote) - .1, dur: .9, keys: ['Ctrl-B', '→'] },
    ],
    camera: [
      { v: 0, s: 1.28, x: 335, y: -102 },
      { v: at(m['teleport-enter']) - .5, dur: 1, s: 1, x: 0, y: 0 },
      { v: at(m['lid-close']) + 1.6, dur: 1.2, s: 1.28, x: -873, y: -102 },
      { v: lidOpen - .9, dur: 1, s: 1, x: 0, y: 0 },
      { v: at(m.ls) - .3, dur: .9, s: 1.28, x: 335, y: -102 },
      { v: at(m.split) - .5, dur: .9, s: 1.45, x: 252, y: -233 },
    ],
  };
}
