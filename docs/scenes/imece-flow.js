// imece: seven agents, each on its own model, stand in a ring: the network, with no server in the middle.
// Two of them work a board: each takes a card from its queue and sends it into the ring, another agent takes
// it, finishes it ("done!") and sends it back, and the card lands in that board's done column. Meanwhile the
// other agents give work to each other too.
// Load after stick.js. Use as <stick-scene scene="imece-flow" play="view"></stick-scene>.
(function () {
  const SC = (window.SCENES = window.SCENES || {});
  const R = window.RIG;
  const { C, E, P, mix, legs, fig, inkFill, rr, ln, text, seg, breathe, pulse, plane, arcPt, tickBadge, bubble, sparks } = R;

  const ADD = '#dafbe1', ADD_INK = '#1a7f37';
  const RING = { cx: 0, cy: -36, rx: 190, ry: 36 };
  const at = (deg) => [RING.cx + Math.cos((deg * Math.PI) / 180) * RING.rx, RING.cy - Math.sin((deg * Math.PI) / 180) * RING.ry];
  // Back of the ring is smaller, front is bigger. Agents face the middle unless they work a board.
  const mk = (deg, name, col, dark, far, sx) => {
    const [x, y] = at(deg);
    const s = 0.74 + (0.18 * (y + 72)) / 72;
    return { x, y, s, sx: sx ?? (x < -1 ? 1 : -1), name, col, dark, far };
  };
  const AG = [
    mk(180, 'claude', '#d97757', '#a8553a', '#e8b7a3', -1),
    mk(140, 'gpt', '#3d7a8c', '#2a5866', '#a9c9d1'),
    mk(90, 'mistral', '#c0392b', '#8e2a20', '#e8aaa3', 1),
    mk(40, 'gemini', '#2b2b2b', '#111111', '#a6a6a6'),
    mk(0, 'llama', '#7a5cc2', '#553d94', '#c9bce8', 1),
    mk(290, 'deepseek', '#2f6fd6', '#1f4f9e', '#a9c4ef'),
    mk(250, 'qwen', '#b8860b', '#8a6408', '#e6cf8f'),
  ];
  const ORDER = AG.map((a, i) => i).sort((p, q) => AG[p].y - AG[q].y);

  // Boards: the queue column is the one next to its agent.
  const COL = 37;
  const BOARDS = [
    { owner: 0, x: -272, y: -148, w: 74, h: 76, queueCol: 1, doneCol: 0 },
    { owner: 4, x: 198, y: -148, w: 74, h: 76, queueCol: 0, doneCol: 1 },
  ];
  const SLOT = (b, col, row) => [b.x + col * COL + COL / 2, b.y + 30 + row * 16];
  const QUEUE = (b, row) => SLOT(b, b.queueCol, row), DONE = (b, row) => SLOT(b, b.doneCol, row);

  // Board jobs: the board's agent takes queue row `row` and sends it to agent `to`; it comes back to done row `row`.
  // Peer jobs: agent `from` makes a card and gives it to agent `to`.
  const JOBS = [
    { board: 0, row: 0, to: 3, t0: 0.9 },
    { from: 6, to: 2, t0: 1.2 },
    { board: 1, row: 0, to: 1, t0: 1.5 },
    { board: 0, row: 1, to: 5, t0: 3.2 },
    { board: 1, row: 1, to: 3, t0: 4.3 },
    { from: 1, to: 6, t0: 2.0 },
    { board: 0, row: 2, to: 2, t0: 4.8 },
  ];
  const FLY = 1.6, THINK = 0.6, WORK = 1.6, SHOW = 0.7;
  const ph = (j) => {
    const arrive = j.t0 + FLY, w0 = arrive + THINK, w1 = w0 + WORK, d1 = w1 + SHOW, back = d1 + FLY;
    return { arrive, w0, w1, d1, back };
  };
  const HOLD = P({ hF: [22, -76], hB: [14, -73], head: [8, -114], chest: [4, -89], hang: 0 });
  const REST = P({ hF: [12, -60], hB: [-4, -52] });
  const CHEER = P({ hF: [30, -114], hB: [-4, -54], head: [6, -117] });

  function ring(g) {
    g.save();
    g.beginPath();
    g.ellipse(RING.cx, RING.cy, RING.rx, RING.ry, 0, 0, Math.PI * 2);
    g.lineWidth = 1.6;
    g.strokeStyle = '#cfcfcf';
    g.setLineDash([5, 5]);
    g.stroke();
    g.restore();
  }

  function board(g, b, bs) {
    ln(g, b.x + 14, b.y + b.h, b.x + 8, RING.cy, 2.2);
    ln(g, b.x + b.w - 14, b.y + b.h, b.x + b.w - 8, RING.cy, 2.2);
    rr(g, b.x, b.y, b.w, b.h, 5);
    inkFill(g, C.paper, 1.7);
    ln(g, b.x, b.y + 16, b.x + b.w, b.y + 16, 1.3);
    ln(g, b.x + COL, b.y + 16, b.x + COL, b.y + b.h, 1, '#d6d6d6');
    text(g, 'done', b.x + b.doneCol * COL + COL / 2, b.y + 11.5, 8.5, ADD_INK);
    text(g, 'queue', b.x + b.queueCol * COL + COL / 2, b.y + 11.5, 8.5, C.ink);
    for (let r = 0; r < 3; r++) {
      if (bs.qk[r] > 0) {
        const [x, y] = QUEUE(b, r);
        g.save();
        g.translate(x, y);
        g.scale(bs.qk[r], bs.qk[r]);
        rr(g, -13, -6, 26, 12, 2);
        inkFill(g, C.butter, 1.2);
        ln(g, -8, 0, 6, 0, 1.4, '#b98a1a');
        g.restore();
      }
    }
    for (let r = 0; r < 3; r++) {
      if (bs.dk[r] > 0) {
        const [x, y] = DONE(b, r);
        const z = E.back(Math.min(1, bs.dk[r]));
        g.save();
        g.translate(x, y);
        g.scale(z, z);
        rr(g, -13, -6, 26, 12, 2);
        inkFill(g, ADD, 1.2, ADD_INK);
        ln(g, -8, 0, 2, 0, 1.4, '#7cc48e');
        g.restore();
        tickBadge(g, x + 11, y - 5, bs.dtick[r], 5, ADD, ADD_INK);
      }
    }
  }

  // The card an agent holds: butter, a green progress bar while it works, green with a tick when it is done.
  function heldCard(g, J, k, prog, tickK) {
    if (k <= 0) {
      return;
    }
    const cx = (J.w.handF[0] + J.w.handB[0]) / 2, cy = (J.w.handF[1] + J.w.handB[1]) / 2 - 2;
    const done = prog >= 1;
    g.save();
    g.globalAlpha *= Math.min(1, k);
    rr(g, cx - 13, cy - 8, 26, 16, 2);
    inkFill(g, done ? ADD : C.butter, 1.2, done ? ADD_INK : C.ink);
    if (prog > 0 && !done) {
      rr(g, cx - 9, cy + 1, 18, 4, 1.5);
      inkFill(g, C.paper, 1);
      rr(g, cx - 9, cy + 1, Math.max(2, 18 * prog), 4, 1.5);
      g.fillStyle = '#7cc48e';
      g.fill();
      ln(g, cx - 9, cy - 3, cx + 5, cy - 3, 1.4, '#b98a1a');
    } else {
      ln(g, cx - 9, cy - 3, cx + 6, cy - 3, 1.4, done ? '#7cc48e' : '#b98a1a');
      ln(g, cx - 9, cy + 2, cx + 2, cy + 2, 1.4, done ? '#7cc48e' : '#b98a1a');
    }
    g.restore();
    R.frontArm(g, J);
    tickBadge(g, cx + 13, cy - 8, tickK, 6, ADD, ADD_INK);
  }
  // A result flies back as a green paper plane.
  function greenPlane(g, a, b, k, h, size) {
    if (k <= 0 || k >= 1) {
      return;
    }
    const p = arcPt(a, b, h, k), q = arcPt(a, b, h, Math.min(1, k + 0.02));
    g.save();
    g.translate(p[0], p[1]);
    g.rotate(Math.atan2(q[1] - p[1], q[0] - p[0]));
    g.scale(size, size);
    g.beginPath();
    g.moveTo(9, 0);
    g.lineTo(-7, -6);
    g.lineTo(-3, 0);
    g.lineTo(-7, 6);
    g.closePath();
    inkFill(g, ADD, 1.3, ADD_INK);
    ln(g, 9, 0, -3, 0, 1, ADD_INK);
    g.restore();
  }
  const holdPt = (i) => {
    const a = AG[i];
    return [a.x + a.sx * 18 * a.s, a.y - 76 * a.s];
  };

  SC['imece-flow'] = {
    dur: 12,
    width: 580,
    label: 'Seven robot agents on different models stand in a ring with no server in the middle. Two of them keep a board: each takes a task card from its queue and sends it across the ring, another agent finishes it and sends it back, and it lands in that board\'s done column. The other agents pass work to each other at the same time.',
    draw(g, S) {
      const T = S.on ? S.u * this.dur : -1;
      const t = S.t;
      const fade = T >= 0 ? 1 - seg(T, this.dur - 0.45, this.dur) : 0;
      const st = AG.map(() => ({ hold: 0, card: 0, prog: 0, tick: 0, glow: 0, think: 0, happy: 0, done: 0, write: 0, take: 0, takeRow: 0, cheer: 0 }));
      const bst = BOARDS.map(() => ({ qk: [1, 1, 1], dk: [0, 0, 0], dtick: [0, 0, 0] }));
      const flying = [];
      if (T >= 0) {
        for (const j of JOBS) {
          const p = ph(j), w = st[j.to];
          const b = j.board != null ? BOARDS[j.board] : null;
          if (b) {
            const bs = bst[j.board], o = st[b.owner];
            const r = E.soft(seg(T, j.t0 - 0.6, j.t0 - 0.3)) * (1 - E.soft(seg(T, j.t0, j.t0 + 0.3)));
            if (r > o.take) {
              o.take = r;
              o.takeRow = j.row;
            }
            bs.qk[j.row] = Math.max(1 - E.in(seg(T, j.t0 - 0.05, j.t0 + 0.12)), 1 - fade);
            bs.dk[j.row] = seg(T, p.back - 0.05, p.back + 0.15) * fade;
            bs.dtick[j.row] = seg(T, p.back + 0.1, p.back + 0.4) * fade;
            o.cheer = Math.max(o.cheer, E.back(seg(T, p.back, p.back + 0.3)) * (1 - E.soft(seg(T, p.back + 0.5, p.back + 0.8))));
          } else {
            const gv = st[j.from];
            gv.hold = Math.max(gv.hold, E.soft(seg(T, j.t0 - 0.6, j.t0 - 0.35)) * (1 - E.soft(seg(T, j.t0, j.t0 + 0.3))));
            gv.card = Math.max(gv.card, seg(T, j.t0 - 0.45, j.t0 - 0.3) * (1 - seg(T, j.t0 - 0.05, j.t0)));
            gv.hold = Math.max(gv.hold, E.soft(seg(T, p.back - 0.35, p.back - 0.1)) * (1 - E.soft(seg(T, p.back + 0.7, p.back + 1.0))));
            if (T >= p.back - 0.05) {
              gv.card = Math.max(gv.card, seg(T, p.back - 0.05, p.back + 0.05) * (1 - seg(T, p.back + 0.7, p.back + 0.85)));
              gv.prog = 1;
              gv.tick = seg(T, p.back + 0.05, p.back + 0.3) * (1 - seg(T, p.back + 0.7, p.back + 0.85));
              gv.happy = seg(T, p.back, p.back + 0.05) * (1 - seg(T, p.back + 0.8, p.back + 0.85));
            }
          }
          w.hold = Math.max(w.hold, E.soft(seg(T, p.arrive - 0.3, p.arrive - 0.05)) * (1 - E.soft(seg(T, p.d1, p.d1 + 0.3))));
          w.card = Math.max(w.card, seg(T, p.arrive - 0.05, p.arrive + 0.05) * (1 - seg(T, p.d1 - 0.05, p.d1)));
          w.think = Math.max(w.think, E.soft(seg(T, p.arrive, p.arrive + 0.2)) * (1 - E.soft(seg(T, p.w0 - 0.1, p.w0 + 0.1))));
          const working = E.soft(seg(T, p.w0, p.w0 + 0.1)) * (1 - E.soft(seg(T, p.w1, p.w1 + 0.1)));
          w.write = Math.max(w.write, working);
          w.glow = Math.max(w.glow, working, w.think * 0.4);
          if (T >= p.arrive && T < p.d1) {
            w.prog = seg(T, p.w0, p.w1);
            w.tick = seg(T, p.w1, p.w1 + 0.25);
          }
          w.done = Math.max(w.done, seg(T, p.w1, p.w1 + 0.15) * (1 - seg(T, p.d1 - 0.1, p.d1 + 0.05)));
          w.happy = Math.max(w.happy, seg(T, p.w1, p.w1 + 0.05) * (1 - seg(T, p.d1 + 0.3, p.d1 + 0.35)));
          const from = b ? QUEUE(b, j.row) : holdPt(j.from);
          const home = b ? DONE(b, j.row) : holdPt(j.from);
          const outK = seg(T, j.t0, p.arrive), backK = seg(T, p.d1, p.back);
          if (outK > 0 && outK < 1) {
            flying.push({ task: true, a: from, b: holdPt(j.to), k: outK });
          }
          if (backK > 0 && backK < 1) {
            flying.push({ task: false, a: holdPt(j.to), b: home, k: backK });
          }
          if (T >= p.w1 && T < p.w1 + 0.7) {
            flying.push({ sparks: true, i: j.to, k: seg(T, p.w1, p.w1 + 0.7) });
          }
        }
      }

      const idleW = T < 0 ? E.soft(Math.min(1, (S.since ?? 9) / 0.8)) : 1 - E.soft(seg(T, 0, 0.4));
      ring(g);
      const poses = AG.map((a, i) => {
        const s = st[i], tt = t + i * 1.37;
        let pose = breathe(REST, tt);
        pose = mix(pose, P({ hF: [10, -96], head: [7, -116], hB: [-4, -54] }), pulse(t, 7, 0.3 + i * 0.7, 1.8) * idleW);
        const bob = s.write > 0.3 ? Math.sin(tt * 20) * 1.6 : 0;
        pose = mix(pose, P({ ...HOLD, hF: [22, -76 + bob], head: [9 - s.think * 2, -113 + s.think] }), s.hold);
        const b = BOARDS.find((x) => x.owner === i);
        if (b) {
          const q = QUEUE(b, s.takeRow);
          pose = mix(pose, P({ hF: R.toLocal([q[0] - a.sx * 6, q[1]], a.x, a.y, a.s, a.sx), hB: [-4, -54], head: [9, -114], chest: [3, -90] }), s.take);
          pose = mix(pose, CHEER, s.cheer);
        }
        return legs(pose, 0, 0, { arms: false });
      });

      for (const i of ORDER) {
        const a = AG[i], s = st[i];
        BOARDS.forEach((b, bi) => b.owner === i && board(g, b, bst[bi]));
        const blink = s.think > 0.5 ? pulse(t, 0.9, 0.2, 0.15) > 0.5 : pulse(t + i, 4.3, 1.2, 0.15) > 0.5;
        const happy = s.happy > 0.5;
        const J = fig(g, poses[i], a.x, a.y, { s: a.s, sx: a.sx, ink: a.col, far: a.far, bot: { col: a.col, dark: a.dark, glow: s.glow, blink: blink && !happy, happy } });
        J.ink = a.col;
        heldCard(g, J, s.card, s.prog, s.tick);
        text(g, a.name, a.x, a.y + 14, 8.5, C.muted);
      }

      for (const f of flying) {
        if (f.sparks) {
          const p = holdPt(f.i);
          sparks(g, p[0], p[1] - 6, f.k, 16, 6, ADD_INK);
        } else if (f.task) {
          plane(g, f.a, f.b, E.sm(f.k), 46, 0.85);
        } else {
          greenPlane(g, f.a, f.b, E.sm(f.k), 46, 0.95);
        }
      }
      AG.forEach((a, i) => {
        const k = st[i].done;
        if (k > 0) {
          const hx = a.x + a.sx * 6 * a.s, hy = a.y - 116 * a.s;
          bubble(g, a.sx < 0 ? hx - 30 : hx + 30, hy - 10, 'done!', k, { tail: a.sx < 0 ? 22 : -22, size: 9 });
        }
      });
    },
  };
})();
