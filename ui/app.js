// The run inspector's poll.
//
// One second, two endpoints, and a diff against what is already on screen. The
// page is deliberately not re-rendered wholesale: a run page that reloads every
// second loses your scroll position and whichever step you had expanded, which
// makes the interesting moment the hardest one to watch.

const POLL_MS = 1000;

const VIEWS = ['view-runs', 'view-run', 'view-orders', 'view-devoff', 'view-error'];

const el = (id) => document.getElementById(id);
const show = (id) => { for (const v of VIEWS) el(v).hidden = v !== id; };

// what the user has expanded, kept across polls.
const opened = new Set();
// steps already on screen, so a new one can be animated exactly once.
let known = new Set();
let historyView = 'timeline';
let runID = null;
// null until /api/dev answers. the Orders link stays hidden until then rather
// than appearing and vanishing on the first poll.
let devMode = null;

function routeOf() {
  const m = location.pathname.match(/^\/runs\/([A-Za-z0-9_-]{1,64})$/);
  return m ? m[1] : null;
}

const onOrders = () => location.pathname === '/orders';

async function getJSON(path) {
  const res = await fetch(path, { headers: { accept: 'application/json' } });
  if (!res.ok) throw new Error(`${path} returned ${res.status}`);
  return res.json();
}

function stale(isStale, message) {
  el('live').classList.toggle('is-stale', isStale);
  el('live-text').textContent = isStale ? 'no connection' : 'live';
  if (isStale && message) el('error-text').textContent = message;
}

function pill(status) {
  const span = document.createElement('span');
  span.className = `pill ${status}`;
  span.textContent = status === 'running' ? 'running'
    : status === 'done' ? 'done'
    : status === 'blocked' ? 'needs approval'
    : 'waiting';
  return span;
}

// ---------- the run list ----------

function renderRuns(data) {
  const body = el('runs-body');
  body.replaceChildren();

  const runs = data.runs || [];
  el('runs-empty').hidden = runs.length > 0;

  for (const run of runs) {
    const tr = document.createElement('tr');

    const status = document.createElement('td');
    status.append(pill(run.status));

    const id = document.createElement('td');
    const link = document.createElement('a');
    link.href = `/runs/${run.run_id}`;
    link.textContent = run.run_id;
    id.append(link);

    const steps = document.createElement('td');
    steps.className = 'count';
    steps.textContent = run.steps;

    const said = document.createElement('td');
    said.className = 'said';
    said.textContent = run.ticket || '';

    tr.append(status, id, steps, said);
    body.append(tr);
  }
}

// ---------- one run ----------

function summarise(step) {
  // a one-line gist, so the timeline is readable without expanding anything.
  // the shapes are the engine's: a model response, a tool result, the ticket.
  const v = step.value;
  if (step.kind === 'ticket') return typeof v === 'string' ? v : JSON.stringify(v);

  if (step.kind === 'model') {
    const msg = v && v.choices && v.choices[0] && v.choices[0].message;
    if (!msg) return 'no choices';
    const calls = msg.tool_calls || [];
    if (calls.length) return `asked for ${calls.map((c) => c.function.name).join(', ')}`;
    return msg.content || 'empty reply';
  }

  if (typeof v === 'string') {
    let parsed;
    try {
      parsed = JSON.parse(v);
    } catch {
      // a tool that answers in prose, like the refund policy.
      return v.length > 150 ? `${v.slice(0, 150)}…` : v;
    }
    return describe(parsed, v);
  }
  return JSON.stringify(v);
}

// describe turns a tool result into one line. The shapes are the fake
// services': a ledger is a list of entries with a kind, an order has an item,
// an email has a recipient. Anything else falls back to its field names, which
// is dull but never wrong.
function describe(parsed, raw) {
  if (Array.isArray(parsed)) {
    if (!parsed.length) return 'nothing found';

    // counting by kind is what makes the duplicate visible at a glance:
    // "2 charges" on one order and "1 charge" on the others.
    const kinds = parsed.map((entry) => entry && entry.kind).filter(Boolean);
    if (kinds.length === parsed.length) {
      const counts = new Map();
      for (const kind of kinds) counts.set(kind, (counts.get(kind) || 0) + 1);
      return [...counts].map(([kind, n]) => `${n} ${kind}${n === 1 ? '' : 's'}`).join(', ');
    }
    return `${parsed.length} entries`;
  }

  if (parsed === null || typeof parsed !== 'object') return String(parsed);

  if (parsed.error) return `refused: ${parsed.error}`;
  if (parsed.kind && parsed.id) return `${parsed.kind} ${parsed.id}`;
  if (parsed.to && parsed.id) return `sent to ${parsed.to}`;
  if (parsed.item) return `${parsed.item}${parsed.status ? `, ${parsed.status}` : ''}`;

  const keys = Object.keys(parsed);
  return keys.length ? keys.slice(0, 6).join(', ') : raw;
}

function renderTimeline(steps) {
  const list = el('timeline');
  const seen = new Set();
  list.replaceChildren();

  for (const step of steps) {
    seen.add(step.name);

    const li = document.createElement('li');
    li.className = `kind-${step.kind}`;

    const top = document.createElement('div');
    top.className = 'step-top';

    const name = document.createElement('span');
    name.className = 'step-name';
    name.textContent = step.name;

    const kind = document.createElement('span');
    kind.className = 'step-kind';
    kind.textContent = step.kind;

    top.append(name, kind);

    const sum = document.createElement('p');
    sum.className = 'step-sum';
    sum.textContent = summarise(step);

    const toggle = document.createElement('button');
    toggle.type = 'button';
    toggle.className = 'step-open';
    const isOpen = opened.has(step.name);
    toggle.textContent = isOpen ? '− hide result' : '+ show result';

    const pre = document.createElement('pre');
    pre.className = 'step-json';
    pre.textContent = JSON.stringify(step.value, null, 2);
    pre.hidden = !isOpen;

    toggle.addEventListener('click', () => {
      pre.hidden = !pre.hidden;
      toggle.textContent = pre.hidden ? '+ show result' : '− hide result';
      if (pre.hidden) opened.delete(step.name);
      else opened.add(step.name);
    });

    li.append(top, sum, toggle, pre);
    list.append(li);
  }

  known = seen;
}

function renderCompact(steps) {
  const list = el('timeline');
  list.replaceChildren();

  // group each model call with the tools it asked for: one turn of the loop.
  const turns = new Map();
  for (const step of steps) {
    const turn = step.turn ?? 0;
    if (!turns.has(turn)) turns.set(turn, []);
    turns.get(turn).push(step);
  }

  for (const [turn, group] of turns) {
    const box = document.createElement('div');
    box.className = 'turn';

    const head = document.createElement('h3');
    head.textContent = turn === 0 ? 'ticket' : `turn ${turn}`;

    const ul = document.createElement('ul');
    for (const step of group) {
      const li = document.createElement('li');
      const b = document.createElement('b');
      b.textContent = step.name;
      li.append(b, document.createTextNode(` — ${summarise(step)}`));
      ul.append(li);
    }

    box.append(head, ul);
    list.append(box);
  }
}

function renderRun(data) {
  el('run-id').textContent = data.run_id;
  el('run-steps').textContent = data.steps.length;
  el('run-models').textContent = data.steps.filter((s) => s.kind === 'model').length;
  el('run-tools').textContent = data.steps.filter((s) => s.kind === 'tool').length;

  const status = el('run-status');
  status.replaceChildren(pill(data.status));

  const ticket = data.steps.find((s) => s.kind === 'ticket');
  el('io-input').textContent = ticket ? summarise(ticket) : 'no ticket recorded';

  const answer = el('io-output');
  if (data.answer) {
    answer.textContent = data.answer;
    answer.classList.remove('pending');
  } else {
    answer.textContent = 'Not available until the run finishes.';
    answer.classList.add('pending');
  }

  el('history-json').hidden = historyView !== 'json';
  el('timeline').hidden = historyView === 'json';

  if (historyView === 'json') {
    const asObject = {};
    for (const step of data.steps) asObject[step.name] = step.value;
    el('history-json').textContent = JSON.stringify(asObject, null, 2);
  } else if (historyView === 'compact') {
    renderCompact(data.steps);
  } else {
    renderTimeline(data.steps);
  }

  renderApprovals(data);
  renderMail(data.emails);
}

// ---------- approvals ----------

function renderApprovals(data) {
  const box = el('approvals');
  const body = el('pending-body');
  const waiting = data.waiting || [];

  // hidden entirely when there is nothing to decide. a panel that is usually
  // empty is a panel people stop reading.
  box.hidden = waiting.length === 0;
  body.replaceChildren();

  for (const item of waiting) {
    const li = document.createElement('li');

    const head = document.createElement('div');
    head.className = 'pending-head';

    const name = document.createElement('span');
    name.className = 'step-name';
    name.textContent = item.event;
    head.append(name);

    const why = document.createElement('p');
    why.className = 'step-sum';
    why.textContent = item.why || 'this needs a decision before the run can go on';

    const actions = document.createElement('div');
    actions.className = 'pending-actions';

    const note = document.createElement('input');
    note.placeholder = 'note, optional';
    note.className = 'note-input';

    const approve = document.createElement('button');
    approve.textContent = 'Approve';
    approve.addEventListener('click', () => decide(data.run_id, item.event, 'approved', note.value, approve));

    const reject = document.createElement('button');
    reject.className = 'ghost';
    reject.textContent = 'Reject';
    reject.addEventListener('click', () => decide(data.run_id, item.event, 'rejected', note.value, reject));

    actions.append(note, approve, reject);
    li.append(head, why, actions);
    body.append(li);
  }
}

async function decide(runID, event, verdict, note, button) {
  // disabled immediately: the first decision wins at the server, and a second
  // click would come back 409 and look like a bug rather than the rule.
  for (const b of button.parentElement.querySelectorAll('button')) b.disabled = true;

  try {
    const res = await fetch(`/runs/${runID}/approve`, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ event, decision: verdict, by: 'inspector', note }),
    });
    const body = await res.json();
    if (!res.ok) {
      button.parentElement.querySelectorAll('button').forEach((b) => { b.disabled = false; });
      alert(body.error || `rejected with ${res.status}`);
      return;
    }
    tick();
  } catch (err) {
    alert(err.message);
  }
}

function rupees(paise) {
  return `₹${(paise / 100).toLocaleString('en-IN', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`;
}

function renderLedger(ledger) {
  const body = el('ledger-body');
  body.replaceChildren();

  if (!ledger || !ledger.length) {
    el('ledger-net').textContent = 'nothing charged yet';
    return;
  }

  let net = 0;
  for (const row of ledger) {
    net += row.kind === 'refund' ? -row.amount_paise : row.amount_paise;

    const tr = document.createElement('tr');
    const kind = document.createElement('td');
    kind.className = `kind-${row.kind}`;
    kind.textContent = `${row.kind} ${row.id}`;

    // which order an entry belongs to matters now that the pane covers all of
    // them, where in the run view there was only ever one.
    const order = document.createElement('td');
    order.className = 'ledger-order';
    order.textContent = row.order_id || '';

    const amt = document.createElement('td');
    amt.className = 'amt';
    amt.textContent = (row.kind === 'refund' ? '−' : '') + rupees(row.amount_paise);

    tr.append(kind, order, amt);
    body.append(tr);
  }

  const refunds = ledger.filter((r) => r.kind === 'refund').length;
  el('ledger-net').textContent = `net ${rupees(net)} · ${refunds} refund${refunds === 1 ? '' : 's'}`;
}

function renderMail(emails) {
  const body = el('mail-body');
  body.replaceChildren();

  if (!emails || !emails.length) {
    const li = document.createElement('li');
    li.className = 'subj';
    li.textContent = 'nothing sent';
    body.append(li);
    return;
  }

  for (const mail of emails) {
    const li = document.createElement('li');
    const to = document.createElement('div');
    to.className = 'to';
    to.textContent = mail.to;
    const subj = document.createElement('div');
    subj.className = 'subj';
    subj.textContent = mail.subject;
    li.append(to, subj);
    body.append(li);
  }
}

// ---------- orders ----------
//
// The demo's setup, moved off the terminal. Everything here writes, so none of
// it exists unless the agent was started with --dev.

// which row is being edited, kept across polls so a poll cannot close the form
// under the cursor.
let editing = null;

function renderOrders(data) {
  const body = el('orders-body');
  const orders = data.orders || [];
  el('orders-empty').hidden = orders.length > 0;

  body.replaceChildren();
  for (const order of orders) {
    body.append(editing === order.id ? editRow(order) : orderRow(order));
  }
  renderLedger(data.ledger);
}

function cell(text, cls) {
  const td = document.createElement('td');
  if (cls) td.className = cls;
  td.textContent = text;
  return td;
}

function orderRow(order) {
  const tr = document.createElement('tr');

  const id = document.createElement('td');
  const code = document.createElement('span');
  code.className = 'step-name';
  code.textContent = order.id;
  id.append(code);

  const surplus = document.createElement('td');
  surplus.className = 'amt';
  surplus.textContent = rupees(order.surplus_paise);
  if (order.surplus_paise > 0) surplus.classList.add('kind-refund');
  // the badge is the thing worth seeing: it says this order will stop for a
  // person before any refund is issued.
  if (order.needs_approval) {
    const flag = document.createElement('span');
    flag.className = 'pill blocked';
    flag.textContent = 'needs approval';
    surplus.append(document.createTextNode(' '), flag);
  }

  const actions = document.createElement('td');
  actions.className = 'row-actions';
  actions.append(
    rowButton('+ charge', () => addCharge(order.id)),
    rowButton('Edit', () => { editing = order.id; tick(); }),
    rowButton('Delete', () => deleteOrder(order.id), 'danger'),
  );

  tr.append(
    id,
    cell(order.item, 'said'),
    cell(rupees(order.amount_paise), 'amt'),
    cell(order.charges, 'count'),
    cell(rupees(order.charged_paise), 'amt'),
    cell(order.refunded_paise ? rupees(order.refunded_paise) : '—', 'amt'),
    surplus,
    actions,
  );
  return tr;
}

// editRow changes what the order is worth, never what was charged. Moving the
// worth is how you push an order over the approval threshold without touching
// the provider's record of what happened.
function editRow(order) {
  const tr = document.createElement('tr');
  tr.className = 'editing';

  const id = document.createElement('td');
  const code = document.createElement('span');
  code.className = 'step-name';
  code.textContent = order.id;
  id.append(code);

  const item = document.createElement('input');
  item.className = 'note-input';
  item.value = order.item;

  const amount = document.createElement('input');
  amount.type = 'number';
  amount.min = '1';
  amount.className = 'note-input';
  amount.value = order.amount_paise / 100;

  const itemCell = document.createElement('td');
  itemCell.append(item);

  const amountCell = document.createElement('td');
  amountCell.colSpan = 5;
  amountCell.append(amount);

  const actions = document.createElement('td');
  actions.className = 'row-actions';
  actions.append(
    rowButton('Save', () => saveOrder(order.id, item.value, amount.value)),
    rowButton('Cancel', () => { editing = null; tick(); }),
  );

  tr.append(id, itemCell, amountCell, actions);
  return tr;
}

function rowButton(label, onClick, cls) {
  const b = document.createElement('button');
  b.type = 'button';
  b.className = cls === 'danger' ? 'ghost danger' : 'ghost';
  b.textContent = label;
  b.addEventListener('click', onClick);
  return b;
}

async function send(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: body ? { 'content-type': 'application/json' } : undefined,
    body: body ? JSON.stringify(body) : undefined,
  });
  const text = await res.text();
  const parsed = text ? JSON.parse(text) : {};
  if (!res.ok) throw new Error(parsed.error || `rejected with ${res.status}`);
  return parsed;
}

function orderNote(message) {
  el('order-note').textContent = message || '';
}

async function addCharge(id) {
  try {
    orderNote('');
    // no amount: charge it again for what it is worth, which is the duplicate.
    await send('POST', `/api/orders/${id}/charges`, {});
    tick();
  } catch (err) {
    orderNote(err.message);
  }
}

async function saveOrder(id, item, rupeesValue) {
  try {
    orderNote('');
    await send('PATCH', `/api/orders/${id}`, {
      item,
      amount_paise: Math.round(Number(rupeesValue) * 100),
    });
    editing = null;
    tick();
  } catch (err) {
    orderNote(err.message);
  }
}

async function deleteOrder(id) {
  if (!confirm(`Delete order ${id} and every charge and refund on it?`)) return;
  try {
    orderNote('');
    await send('DELETE', `/api/orders/${id}`);
    tick();
  } catch (err) {
    orderNote(err.message);
  }
}

async function resetAll() {
  if (!confirm('Delete every order, charge, refund, email and run?')) return;
  try {
    orderNote('');
    const out = await send('POST', '/api/reset');
    orderNote(out.failed ? out.failed.join('; ') : 'cleared');
    editing = null;
    tick();
  } catch (err) {
    orderNote(err.message);
  }
}

// ---------- wiring ----------

function crumbs() {
  const nav = el('crumbs');
  nav.replaceChildren();
  if (!runID) return;

  const link = document.createElement('a');
  link.href = '/';
  link.textContent = 'runs';
  nav.append(link, document.createTextNode(` / ${runID}`));
}

async function tick() {
  try {
    if (runID) {
      renderRun(await getJSON(`/api/runs/${runID}`));
      show('view-run');
    } else if (onOrders()) {
      if (devMode === false) { show('view-devoff'); stale(false); return; }
      renderOrders(await getJSON('/api/orders'));
      show('view-orders');
    } else {
      renderRuns(await getJSON('/api/runs'));
      show('view-runs');
    }
    stale(false);
  } catch (err) {
    stale(true, err.message);
    // the last good render stays on screen: blanking the page on one failed
    // poll hides the thing you were watching for.
    if (!known.size && !el('runs-body').childElementCount) show('view-error');
  }
}

el('ticket-form').addEventListener('submit', async (event) => {
  event.preventDefault();
  const note = el('ticket-note');
  note.textContent = '';

  try {
    const res = await fetch('/tickets', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ run_id: el('ticket-run').value, message: el('ticket-msg').value }),
    });
    const body = await res.json();
    if (!res.ok) {
      note.textContent = body.error || `rejected with ${res.status}`;
      return;
    }
    location.href = `/runs/${body.run}`;
  } catch (err) {
    note.textContent = err.message;
  }
});

for (const tab of document.querySelectorAll('.tab')) {
  tab.addEventListener('click', () => {
    historyView = tab.dataset.view;
    for (const other of document.querySelectorAll('.tab')) other.classList.toggle('is-on', other === tab);
    tick();
  });
}

el('btn-raw').addEventListener('click', () => {
  window.open(`/api/runs/${runID}`, '_blank');
});

// the order form and the reset button only exist on the orders page, but the
// document is one template, so they are wired unconditionally.
el('order-form').addEventListener('submit', async (event) => {
  event.preventDefault();
  orderNote('');

  try {
    await send('POST', '/api/orders', {
      id: el('order-id').value.trim(),
      item: el('order-item').value.trim(),
      amount_paise: Math.round(Number(el('order-amount').value) * 100),
      charges: Number(el('order-charges').value) || 2,
    });
    el('order-id').value = '';
    el('order-item').value = '';
    el('order-amount').value = '';
    tick();
  } catch (err) {
    orderNote(err.message);
  }
});

el('btn-reset').addEventListener('click', resetAll);

function navState() {
  for (const link of document.querySelectorAll('#nav a')) {
    const on = link.dataset.nav === (onOrders() ? 'orders' : 'runs');
    link.classList.toggle('is-on', on && !runID);
  }
  el('nav-orders').hidden = devMode !== true;
}

// asked once, not every poll: whether the endpoints exist cannot change while
// the page is open, because it is a flag on a running process.
async function askDevMode() {
  try {
    const out = await getJSON('/api/dev');
    devMode = out.dev === true;
  } catch {
    devMode = false;
  }
  navState();
  tick();
}

runID = routeOf();
crumbs();
navState();
tick();
askDevMode();
setInterval(tick, POLL_MS);
