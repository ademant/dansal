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

if (fails) process.exit(1);
