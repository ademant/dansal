// Table tests for the pure functions of static/v2/v2.js, run by
// TestV2JSPure (v2_script_test.go). Exits non-zero with a message per failure.
const V2 = require(process.argv[2]);
let fails = 0;
function eq(name, got, want) {
  const g = JSON.stringify(got), w = JSON.stringify(want);
  if (g !== w) { fails++; console.log(name + ': got ' + g + ', want ' + w); }
}

// quickRange: Mon 2026-12-21 … Sun 2026-12-27.
eq('today', V2.quickRange('today', new Date(2026, 11, 22, 15)), ['2026-12-22', '2026-12-22']);
eq('weekend from Tue', V2.quickRange('weekend', new Date(2026, 11, 22)), ['2026-12-25', '2026-12-27']);
eq('weekend from Fri', V2.quickRange('weekend', new Date(2026, 11, 25)), ['2026-12-25', '2026-12-27']);
eq('weekend from Sat', V2.quickRange('weekend', new Date(2026, 11, 26)), ['2026-12-26', '2026-12-27']);
eq('weekend from Sun', V2.quickRange('weekend', new Date(2026, 11, 27)), ['2026-12-27', '2026-12-27']);
eq('weekend across month', V2.quickRange('weekend', new Date(2026, 11, 30)), ['2027-01-01', '2027-01-03']);
eq('unknown', V2.quickRange('x', new Date()), null);

eq('fold', V2.fold('Fête À Gand'), 'fete a gand');

const row = { date: '2026-12-25', end: '2026-12-27', country: 'Germany', region: 'Sachsen', town: 'Colditz',
  dances: ['Mazurka'], kinds: ['festival', 'ball'], tags: ['festival', 'bal-folk'], text: 'silvester folk schloss colditz' };
const base = () => ({ kinds: {}, country: '', region: '', town: '', dance: '', q: '', range: null, tag: '', kind: '' });
const cases = [
  ['no filter', {}, true],
  ['one kind hidden, other shown', { kinds: { festival: false } }, true],
  ['all its kinds hidden', { kinds: { festival: false, ball: false } }, false],
  ['kind quick filter', { kind: 'festival' }, true],
  ['kind quick filter miss', { kind: 'session' }, false],
  ['tag', { tag: 'beginners' }, false],
  ['country', { country: 'Germany' }, true],
  ['country miss', { country: 'France' }, false],
  ['region miss', { region: 'Bayern' }, false],
  ['town', { town: 'Colditz' }, true],
  ['dance', { dance: 'Mazurka' }, true],
  ['dance miss', { dance: 'Polka' }, false],
  ['range overlaps end (multi-day)', { range: ['2026-12-26', '2026-12-27'] }, true],
  ['range before', { range: ['2026-12-20', '2026-12-24'] }, false],
  ['range after end', { range: ['2026-12-28', '2026-12-29'] }, false],
  ['text all words', { q: 'colditz folk' }, true],
  ['text missing word', { q: 'colditz polka' }, false],
];
for (const [name, patch, want] of cases) eq(name, V2.rowMatches(row, Object.assign(base(), patch)), want);
eq('row without kinds ignores kind toggles', V2.rowMatches(Object.assign({}, row, { kinds: [] }), Object.assign(base(), { kinds: { ball: false } })), true);

// ── Week calendar (#2286) ──
eq('weekStart Thu', V2.weekStart('2026-12-31'), '2026-12-28');
eq('weekStart Mon', V2.weekStart('2026-12-28'), '2026-12-28');
eq('weekStart Sun', V2.weekStart('2027-01-03'), '2026-12-28');
eq('addDays across year', V2.addDays('2026-12-28', 6), '2027-01-03');
eq('addDays across DST', V2.addDays('2027-03-27', 1), '2027-03-28');
eq('isoWeek 53', V2.isoWeek('2026-12-28'), { week: 53, year: 2026 });
eq('isoWeek 53 in Jan', V2.isoWeek('2027-01-03'), { week: 53, year: 2026 });
eq('isoWeek 1', V2.isoWeek('2027-01-04'), { week: 1, year: 2027 });
eq('isoWeek mid', V2.isoWeek('2026-07-01'), { week: 27, year: 2026 });

const W = '2026-12-28';
const items = [
  { id: 1, date: '2026-12-30', end: '2027-01-02', region: 'Sachsen', country: 'Germany' },   // Wed–Sat, inside
  { id: 2, date: '2026-12-25', end: '2026-12-30', region: 'Grand Est', country: 'France' },  // started before
  { id: 3, date: '2027-01-01', end: '2027-01-05', region: 'BW', country: 'Germany' },        // runs past
  { id: 4, date: '2026-12-28', end: '', region: 'Niedersachsen', country: 'Germany' },
  { id: 5, date: '2027-01-03', end: '2027-01-03', region: 'Niedersachsen', country: 'Germany' },
  { id: 6, date: '2026-12-31', end: '', region: 'Sachsen', country: 'Germany' },             // overlaps id 1 → lane 2
  { id: 7, date: '2027-01-02', end: '', region: '', country: 'Austria' },                    // no region → country
  { id: 8, date: '2027-01-04', end: '', region: 'Sachsen', country: 'Germany' },             // next week
  { id: 9, date: '2026-12-20', end: '2026-12-27', region: 'Sachsen', country: 'Germany' },   // ended before
  { id: 10, date: '2026-12-20', end: '2027-01-10', region: 'Tirol', country: 'Austria' },    // spans the whole week
];
eq('weekPlan', V2.weekPlan(items, W), [
  { region: 'Grand Est', country: 'France', lanes: [[{ id: 2, from: 0, to: 2, openL: true, openR: false }]] },
  { region: 'Niedersachsen', country: 'Germany', lanes: [[{ id: 4, from: 0, to: 0, openL: false, openR: false }, { id: 5, from: 6, to: 6, openL: false, openR: false }]] },
  { region: 'Tirol', country: 'Austria', lanes: [[{ id: 10, from: 0, to: 6, openL: true, openR: true }]] },
  { region: 'Sachsen', country: 'Germany', lanes: [[{ id: 1, from: 2, to: 5, openL: false, openR: false }], [{ id: 6, from: 3, to: 3, openL: false, openR: false }]] },
  { region: 'BW', country: 'Germany', lanes: [[{ id: 3, from: 4, to: 6, openL: false, openR: true }]] },
  { region: 'Austria', country: '', lanes: [[{ id: 7, from: 5, to: 5, openL: false, openR: false }]] },
]);
eq('weekPlan empty', V2.weekPlan([], W), []);

const days = V2.dayPlan(items, W);
eq('dayPlan dates', days.map(d => d.date), ['2026-12-28', '2026-12-29', '2026-12-30', '2026-12-31', '2027-01-01', '2027-01-02', '2027-01-03']);
eq('dayPlan Mon', days[0].items, [
  { id: 2, region: 'Grand Est', note: { t: 'cont', end: '2026-12-30' } },
  { id: 4, region: 'Niedersachsen', note: null },
  { id: 10, region: 'Tirol', note: { t: 'cont', end: '2027-01-10' } },
]);
eq('dayPlan Thu groups region', days[3].items.map(x => [x.id, x.note]), [[1, { t: 'day', k: 2, n: 4 }], [6, null], [10, { t: 'cont', end: '2027-01-10' }]]);
eq('dayPlan Fri beyond', days[4].items.find(x => x.id === 3).note, { t: 'beyond', start: '2027-01-01' });
eq('dayPlan Sat day 4 of 4', days[5].items.find(x => x.id === 1).note, { t: 'day', k: 4, n: 4 });
eq('dayPlan Sun count', days[6].items.map(x => x.id), [3, 5, 10]);

// Directory pages (#2319–#2321).
eq('dirMatch empty', V2.dirMatch({ text: 'Bordun e.V. Bad Kreuznach', upcoming: false }, '', false), true);
eq('dirMatch folded', V2.dirMatch({ text: 'Fête à Gand', upcoming: true }, 'fete', false), true);
eq('dirMatch miss', V2.dirMatch({ text: 'Dresden', upcoming: true }, 'leipzig', false), false);
eq('dirMatch upcoming only', V2.dirMatch({ text: 'Aachen', upcoming: false }, '', true), false);
const dir = [{ name: 'b', count: 1, next: '' }, { name: 'A', count: 5, next: '2027-01-03' }, { name: 'c', count: 5, next: '2027-01-01' }];
eq('dirCompare name', dir.slice().sort(V2.dirCompare('name')).map(x => x.name), ['A', 'b', 'c']);
eq('dirCompare count', dir.slice().sort(V2.dirCompare('count')).map(x => x.name), ['A', 'c', 'b']);
eq('dirCompare next', dir.slice().sort(V2.dirCompare('next')).map(x => x.name), ['c', 'A', 'b']);

if (fails) process.exit(1);
