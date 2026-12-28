"""The nightly ledger promoter reads this repo's mistake ledger by path and by
regex: `git show origin/main:REVIEW.md`, and a kind paragraph must match
`^(?:\\*\\*(\\d+)\\.\\s+|(\\d+)\\.\\s+\\*\\*)([^*]+?)\\*\\*` to be counted,
which its incident dates (`Seen <n>× (<dates>).`) then feed the 3-distinct-days
promotion to a gate-rule issue.

GH-916: #21 (4ae8a278) moved REVIEW.md to `.github/` and its kinds to
unnumbered `**Title** —` bullets; the promoter found no REVIEW.md at the root,
so for ccmorph the ledger was permanently empty and repeated mistakes never
became gate rules. This guard runs the promoter's own path and regex against
this checkout, so a future move or format drift fails here, in `make gate`,
instead of silently deadening the ledger.
"""
import datetime
import re
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
LEDGER = ROOT / "REVIEW.md"
MOVED_AWAY = ROOT / ".github" / "REVIEW.md"

# The promoter's kind regex (lessons:78), copied verbatim: a kind paragraph the
# promoter cannot parse counts as nothing, which is the silent failure this
# guard exists to make loud.
KIND = re.compile(r"^(?:\*\*(\d+)\.\s+|(\d+)\.\s+\*\*)([^*]+?)\*\*")

# A paragraph starts like a kind when a bold span opens it, wherever the line
# starts and however the bullet is spelled: the unnumbered `- **Title** —`
# bullet is the exact shape #21 left behind, and any other list spacing
# (`-  **Title**`, `+ **Title**`, an indented bold paragraph) is the same dead
# ledger the promoter cannot parse. Any line this matches that fails KIND is
# named as a malformed kind paragraph.
STARTS_LIKE_A_KIND = re.compile(r"^\s*(?:[-*+]\s+)?\*\*")

# Any Seen-ish line — the promoter counts dates only from a Seen line attached
# to a kind paragraph it can parse, so a Seen line beside an unparseable kind,
# before any kind, or after the last kind's section, counts as nothing.
SEEN_MARKER = re.compile(r"Seen \d")

# The Seen line is the ledger's count of incident dates; the promoter counts
# distinct days from it, so a paragraph without exactly one, or with an
# undated or letter-x spelling, is a kind that cannot reach promotion.
SEEN_STRICT = re.compile(r"Seen (\d+)× \(([^()]*\d{4}-\d{2}[^()]*)")
SEEN_LOOSE = re.compile(r"Seen \d+[×x]")

# The kinds GH-916 found sitting at the promotion threshold, with the dates
# each was seen. These are recorded incidents, so a later Seen line may add a
# date but may never lose one of these.
DUE = {
    'A deadline only cooperative checks enforce':
        ['2026-11-13', '2026-11-20', '2026-11-24'],
    'A second implementation of a rule the codebase already owns':
        ['2026-11-16', '2026-11-21', '2026-11-24'],
    'A reader that snapshots the names it opens later':
        ['2026-11-14', '2026-11-16', '2026-11-17'],
}

# The ledger's counting rules, ported from `~/.agents/services/symphony/lessons`
# (`ledger()`), the one function the nightly promoter counts a kind's days with.
# A hand-written mirror of these rules drifted from them (GH-1017: two builds
# trusted a ledger line they could not read), so the rules live here once, the
# way KIND above is copied verbatim, and a test below pins them to the tool's
# own self-test cases. When `lessons` changes its counting, change this port.
LEDGER_KIND = re.compile(r"^(?:\*\*(\d+)\.\s+|(\d+)\.\s+\*\*)([^*]+?)\*\*", re.M)
LEDGER_DATE = re.compile(r"\b(20\d\d-\d\d-\d\d)\b")
LEDGER_SEEN = re.compile(r"^Seen (\d+)× \((.*)\)\.$")
FIRST_DAY = "2026-10-26"  # the repo's first commit day (the history squash): the ledger's `since`


def _ledger_chunks(part):
    """[(number, title, last non-empty line)] per kind: the ledger's own chunking."""
    marks = list(LEDGER_KIND.finditer(part))
    out = []
    for i, m in enumerate(marks):
        end = marks[i + 1].start() if i + 1 < len(marks) else len(part)
        chunk = part[m.start():end].split("\n## ", 1)[0]
        lines = [line.strip() for line in chunk.splitlines() if line.strip()]
        out.append((int(m.group(1) or m.group(2)), " ".join(m.group(3).split()).rstrip("."),
                    lines[-1] if lines else ""))
    return out


def _ledger_days(last, since, until):
    seen = LEDGER_SEEN.match(last)
    days = {d.strip() for d in seen.group(2).split(",")} if seen else set()
    return sorted(d for d in days if LEDGER_DATE.fullmatch(d) and since <= d <= until)


def _ledger(text, since="", until="9999"):
    """([(n, title, days)], {kinds named under Gate rules}) — what `lessons` prints, pure."""
    parts = text.split("\n## Gate rules", 1)
    body, gate = parts[0], (parts[1] if len(parts) > 1 else "")
    rows = [(n, t, _ledger_days(last, since, until)) for n, t, last in _ledger_chunks(body)]
    return rows, {int(n) for n in re.findall(r"kind (\d+)\b", gate)}


def test_the_ported_ledger_counts_what_the_lessons_self_test_pins():
    doc = ("# R\n\n**1. A.** Real: x (2026-08-26). Real again 2026-10-31, and 2026-10-31.\n"
           "Seen 2× (2026-08-26, 2026-10-31, 2026-10-31).\n\n"
           "**2. B.** Real 2026-10-01.\nSeen 1× (2026-10-01).\n\n"
           "**3. C.** 2026-10-01 2026-10-02 2026-10-03\nSeen 3× (2026-10-01, 2026-10-02, 2026-10-03).\n\n"
           "## Gate rules\n- kind 3: no C.\n")
    rows, promoted = _ledger(doc)
    assert rows == [(1, "A", ["2026-08-26", "2026-10-31"]), (2, "B", ["2026-10-01"]),
                    (3, "C", ["2026-10-01", "2026-10-02", "2026-10-03"])], rows
    assert promoted == {3}
    assert _ledger("**4. Wrapped\ntitle.** 2026-01-01\nSeen 1× (2026-01-01).\n")[0] == [(4, "Wrapped title", ["2026-01-01"])]
    assert _ledger("## What failure looks like here\n1. **Lost rows.** 2026-02-01\n   Example: `abc`.\nSeen 1× (2026-02-01).\n")[0] == [(1, "Lost rows", ["2026-02-01"])]
    assert _ledger("**7. Q.** Quoted 2026-11-20; due 2027-03-01.\nSeen 1× (2026-11-14).\n", since="2026-11-01", until="2026-11-26")[0] == [(7, "Q", ["2026-11-14"])]
    assert _ledger("**8. No line.** 2026-10-01 2026-10-02 2026-10-03\n")[0] == [(8, "No line", [])]
    # the shape REVIEW.md's pre-squash records had: the ledger counts no day from it
    assert _ledger("**1. A.** x\n  Seen 2× (2026-10, 2026-10 — a note).\n")[0] == [(1, "A", [])]


def _lines():
    return LEDGER.read_text(encoding='utf-8').split('\n')


def paragraphs():
    """(section, kind line number, title, paragraph text) for every line that
    starts like a kind paragraph, parsed or not; a paragraph runs to the next
    kind line or section heading, so its Seen line — on its own line or at the
    end of the kind's own line — belongs to it."""
    lines = _lines()
    starts = [i for i, line in enumerate(lines)
              if KIND.match(line) or STARTS_LIKE_A_KIND.match(line)]
    out = []
    for j, i in enumerate(starts):
        end = starts[j + 1] if j + 1 < len(starts) else len(lines)
        block = lines[i:end]
        stop = next((x for x, b in enumerate(block[1:], 1) if b.startswith('## ')),
                    len(block))
        section = next((b[3:] for b in reversed(lines[:i]) if b.startswith('## ')), '')
        out.append((section, i + 1, KIND.match(lines[i]), '\n'.join(block[:stop])))
    return out


def test_the_ledger_sits_where_the_promoter_reads_it():
    # cause: the promoter runs `git show origin/main:REVIEW.md`; any other
    # location reads as no ledger, and the whole file counts as zero kinds.
    assert LEDGER.is_file(), (
        'cause: REVIEW.md is not at the repository root, where the nightly '
        'ledger promoter reads it (`git show origin/main:REVIEW.md`). '
        'fix: `git mv <wherever it is> REVIEW.md`. (GH-916: #21 moved it to '
        '.github/ and the ledger went silently empty.)')
    assert not MOVED_AWAY.exists(), (
        'cause: REVIEW.md exists at .github/REVIEW.md again beside the root '
        'file, so a reader (or a future mover) can pick the copy the promoter '
        'never reads. fix: keep one copy, at the root. (GH-916)')


def test_every_kind_paragraph_parses_with_the_promoters_regex():
    parsed, unparsed = [], []
    for _, number, m, _ in paragraphs():
        (parsed if m else unparsed).append((number, _lines()[number - 1][:80]))
    assert parsed, (
        'cause: no kind paragraph in REVIEW.md matches the promoter regex '
        '`^(?:\\*\\*(\\d+)\\.\\s+|(\\d+)\\.\\s+\\*\\*)([^*]+?)\\*\\*`, so the '
        'ledger counts nothing. fix: number each kind in the form '
        '`**N. Title**`. (GH-916)')
    assert not unparsed, (
        'cause: kind paragraphs the promoter regex cannot parse (an unnumbered '
        '`**Title**` paragraph, or a kind bullet in any spelling — '
        f'`- **Title**`, `-  **Title**`, `+ **Title**`): {unparsed}. '
        'fix: number each as `**N. Title**`; the kind takes the next number in '
        'its section, and kinds that stay keep theirs (kind numbers are '
        'identity). (GH-916)')


def test_kind_numbers_are_identity_within_each_section():
    # A promotion removes a kind paragraph and leaves its number's gap: the
    # ledger keeps gaps and loses promoted entries, so the guard demands only
    # that within a section every number names one kind and they rise with the
    # file — never renumbered, never reused, never out of order.
    by_section = {}
    for section, _, m, _ in paragraphs():
        if m:
            by_section.setdefault(section, []).append(int(m.group(1) or m.group(2)))
    assert by_section, 'no numbered kind paragraphs'
    for section, numbers in by_section.items():
        assert numbers[0] >= 1, (
            f'cause: a kind number in section {section!r} is not a positive '
            'number. fix: kind numbers start at 1. (GH-916)')
        assert all(a < b for a, b in zip(numbers, numbers[1:])), (
            f'cause: kind numbers in section {section!r} are not strictly '
            'increasing, so a number names more than one kind or arrives out '
            'of order. fix: a new kind takes the next number in its section, '
            'and when a promoted paragraph leaves the file the gap stays — '
            'no renumbering, numbers are identity. (GH-916)')


def test_every_kind_paragraph_carries_one_strict_seen_line():
    # the strict form is `Seen <n>× (<dates>).` with the multiplication sign;
    # the promoter counts distinct days from those dates. And every Seen-ish
    # line must attach to a kind paragraph the promoter can parse: a Seen line
    # beside an unparseable kind, before the first kind, or after the last
    # kind's section counts for nothing, so the guard says so.
    bad, orphaned = [], []
    lines = _lines()
    owners = []  # per line: True if inside a parsed kind paragraph, else False
    parsed = None
    for i, line in enumerate(lines):
        if STARTS_LIKE_A_KIND.match(line) or KIND.match(line):
            parsed = bool(KIND.match(line))
        elif line.startswith('## '):
            parsed = None
        owners.append(parsed)
    for _, number, m, text in paragraphs():
        if not m:
            if SEEN_LOOSE.search(text) or SEEN_MARKER.search(text):
                orphaned.append((number, text.splitlines()[0][:60]))
            continue
        strict = SEEN_STRICT.findall(text)
        loose = SEEN_LOOSE.findall(text)
        if len(strict) != 1 or len(loose) != len(strict):
            bad.append((number, m.group(3)[:60], text.count('Seen')))
    for i, line in enumerate(lines):
        if SEEN_MARKER.search(line) and owners[i] is not True:
            orphaned.append((i + 1, line.strip()[:60]))
    assert not bad, (
        f'cause: kind paragraphs without exactly one dated `Seen <n>× '
        f'(<dates>).` line (line, title, Seen-marker count): {bad}. fix: each '
        'kind carries one Seen line naming the dates of its incidents — '
        'undated, doubled, or letter-x spellings count as nothing to the '
        'promoter. (GH-916)')
    assert not orphaned, (
        'cause: Seen lines attached to no parseable kind paragraph (before any '
        f'kind, beside an unparseable one, or past the last kind): {orphaned}. '
        'fix: number the kind the Seen line counts for as `**N. Title**`, or '
        'remove the Seen line with its kind. (GH-916)')


def _seen_defects(text, since, until):
    """[(section, kind, defect)] for every kind paragraph whose record the ledger would count differently than it reads."""
    parts = text.split("\n## Gate rules", 1)
    bad = []
    for label, part in (("kinds", parts[0]), ("Gate rules", parts[1] if len(parts) > 1 else "")):
        for n, _, last in _ledger_chunks(part):
            rec = LEDGER_SEEN.match(last)
            if rec is None:
                bad.append((label, n, "the paragraph's last line is not `Seen <n>× (<dates>).`: %r" % last[:60]))
                continue
            claimed = [d.strip() for d in rec.group(2).split(",")]
            counted = _ledger_days(last, since, until)
            if claimed != counted:
                bad.append((label, n, "the ledger counts %s of the record's %s" % (counted, claimed)))
            elif int(rec.group(1)) != len(counted):
                bad.append((label, n, "the record says %s, the ledger counts %d" % (rec.group(1), len(counted))))
    return bad


def test_every_seen_record_says_exactly_what_the_ledger_counts():
    # GH-1017: kind 1's record read `Seen 2× (2026-10, 2026-10 — …)`, which the
    # ledger counts as no day at all, so a kind seen twice sat at zero. The
    # `lessons` CLI cannot judge a branch (it reads origin/main:REVIEW.md), so
    # the gate runs the ledger's own counting on this checkout's file.
    until = (datetime.date.today() + datetime.timedelta(days=1)).isoformat()  # a day's slack: a timezone must not turn the gate red
    bad = _seen_defects(LEDGER.read_text(encoding='utf-8'), FIRST_DAY, until)
    assert not bad, (
        f'cause: Seen records the lessons ledger counts differently than they read (section, kind, defect): {bad}. '
        'fix: a kind paragraph ends with one line `Seen <n>× (<date>, <date>, …).` — full `YYYY-MM-DD` '
        f'days, distinct, ascending, from {FIRST_DAY} (the first commit day; earlier incidents take that floor day) '
        'on, n their number; dating notes go in the paragraph text above it, and nothing follows the record. (GH-1017)')


def test_the_seen_record_guard_names_each_defect():
    U = "2026-11-29"

    def doc(record, tail="\n"):
        return "## What failure looks like here\n\n**1. A.** prose\n" + record + tail

    clean = ["  Seen 2× (2026-11-03, 2026-11-04).", "  Seen 1× (2026-10-26)."]
    flagged = [
        "  Seen 2× (2026-10, 2026-11-04).",             # month-only token
        "  Seen 1× (2026-11-04 — a note).",              # prose inside the parentheses
        "  Seen 2× (2026-11-04, 2026-11-04).",           # repeated day
        "  Seen 3× (2026-11-03, 2026-11-04).",           # n above the days
        "  Seen 1× (2026-11-03, 2026-11-04).",           # n below the days
        "  Seen 2× (2026-11-04, 2026-11-03).",           # out of order
        "  Seen 1× (2026-10-25).",                       # before the first commit day
        "  Seen 1× (2099-01-01).",                       # after the window
        "  Seen 1× (2026-11-04). a note",                # prose after the record
        "prose Seen 1× (2026-11-04).",                   # prose before the record
        "  Seen 1x (2026-11-04).",                       # letter x
        "  Seen 1× (2026-11-04).\nmore prose",           # record is not the last line
    ]
    for record in clean:
        assert not _seen_defects(doc(record), FIRST_DAY, U), record
    for record in flagged:
        assert _seen_defects(doc(record), FIRST_DAY, U), record
    assert _seen_defects("## K\n\n**1. A.** prose only\n", FIRST_DAY, U)  # no record at all
    # a `## ` heading ends the last kind's paragraph, so its record is still its last line
    assert not _seen_defects(doc(clean[0], "\n## Caught by checks\n\n- kind 23: x\n"), FIRST_DAY, U)
    # the Gate rules paragraphs are held to the same form
    gate = ("## K\n\n**1. A.** p\n  Seen 1× (2026-11-04).\n\n## Gate rules\n\n"
            "**1. G.** y\n  Seen 1× (2026-10).\n\n## Never blocks\n")
    assert [d[0] for d in _seen_defects(gate, FIRST_DAY, U)] == ["Gate rules"]


def test_the_promotion_threshold_records_keep_their_dates():
    # GH-916's three Seen-3× kinds are recorded incidents. The live ledger may
    # promote one: its paragraph then leaves the kinds section (its number's
    # gap stays), and that is the ledger working, not a failure. So the guard
    # tolerates a fully gone kind but never a kind left with its dates
    # under-reported — a promotion must count what was actually seen.
    seen_by_kind = {m.group(3): SEEN_STRICT.findall(text)[0][1]
                    for _, _, m, text in paragraphs()
                    if m and SEEN_STRICT.findall(text)}
    for kind, dates in DUE.items():
        entry = next((v for k, v in seen_by_kind.items() if k.startswith(kind)), None)
        if entry is None:
            continue  # promoted or otherwise gone: the file lost the whole
            # paragraph, which the promoter itself performs on promotion.
        for date in dates:
            assert date in entry, (
                f'cause: kind {kind!r} lost recorded incident date {date} from '
                f'its Seen line ({entry!r}), under-reporting a promoted kind. '
                'fix: Seen lines record incidents; add dates, never drop them.')


def test_the_header_records_the_no_renumber_process():
    # The issue requires the file header to record: kind numbers are identity —
    # when a promoted paragraph leaves the file, the remaining kinds keep their
    # numbers (no renumber).
    header = []
    for line in _lines():
        if line.startswith('## '):
            break
        header.append(line)
    header = '\n'.join(header)
    assert ('identity' in header and 'promoted' in header
            and 'keep their numbers' in header and 'no renumber' in header), (
        'cause: the file header no longer records the process rule that kind '
        'numbers are identity — that when a promoted paragraph leaves the '
        'file, the remaining kinds keep their numbers (no renumber). fix: '
        'restore that note to the header block above the first section. '
        '(GH-916)')


def test_the_two_sections_name_the_promoter_that_writes_promotions():
    # Each of the two kind sections records that the nightly promoter is now
    # the writer of a promotion: the failure-kinds section says a Seen entry
    # whose dates reach 3 distinct days opens a gate-rule issue; the Gate rules
    # section says the promoter's date opens the rules it files. The ledger's
    # location is test_the_ledger_sits_where_the_promoter_reads_it's claim;
    # this guard speaks about the two sections, so with no ledger to hold a
    # section it has nothing to say — the location guard already failed that
    # tree.
    if not LEDGER.is_file():
        return
    sections, current = {}, None
    for line in _lines():
        if line.startswith('## '):
            current = line[3:]
            sections[current] = []
        elif current is not None:
            sections[current].append(line)
    kinds = '\n'.join(sections.get('What failure looks like here', []))
    gate = '\n'.join(sections.get('Gate rules', []))
    assert kinds and gate, 'the ledger lost one of its two kind sections'
    assert ('nightly' in kinds and 'promoter' in kinds
            and 'Seen' in kinds and '3 distinct days' in kinds
            and 'gate-rule issue' in kinds), (
        "cause: the failure-kinds section does not record that the nightly "
        "ledger promoter writes promotions — that a Seen entry whose dates "
        "reach 3 distinct days opens a gate-rule issue. fix: add that entry "
        "below the section heading. (GH-916)")
    assert ('nightly' in gate and 'promoter' in gate and 'date' in gate), (
        'cause: the Gate rules section does not record that the nightly '
        'promoter opens its rules and that each rule carries the promoter\'s '
        'date. fix: add that entry below the section heading. (GH-916)')


# Each kind's number and title as GH-916 leaves them, per section. Kind numbers
# are identity (REVIEW.md's header says so): a promotion removes a paragraph
# and leaves its number as a gap, a new kind takes a number above the section's
# highest, and a surviving kind keeps its number and title. This record makes
# the gate say so: moving a survivor to another number, shifting the survivors
# down a gap, reusing a retired number, or rewriting a title beyond
# capitalisation fails, naming the section, the number and both titles.
RECORDED = {
    'What failure looks like here': {
        1: 'Backend, identity or credential env leaking into a launch or `claude auth` call',
        2: "A nested launch inheriting the parent session's state",
        3: 'One reader skipping the merged view',
        4: "The user's choice silently overruled",
        5: 'Signals or exit status lost between launcher and claude',
        6: 'A shim rewrite corrupting the forwarded body',
        7: 'A loopback hop or catalogue read with no bound',
        8: 'A runtime floor or upstream CLI contract assumed',
        9: 'A redaction helper whose error path returns the secret it was meant to hide',
        10: 'A deadline only some documented paths arm',
        11: 'An observer still looking for the child process after the component moved in-process',
        12: 'A fix wired into the entry point the default path no longer takes',
        13: 'A test that cannot fail',
        14: 'A new writer reusing a field whose contract says otherwise',
        15: 'A ported normalizer whose search string equals its replacement',
        16: 'A deadline only cooperative checks enforce',
        17: 'Timer semantics swapped in a port',
        18: 'A per-wait timer that forgets one of the waits it names',
        19: 'A cleanup gated on a handle its own helper clears first',
        20: 'A path check that forgets a link can sit on a parent directory',
        21: 'An upgrade deleting a file a running process still references',
        22: 'An upgrade changing the argv contract a running launcher still uses',
        23: 'A reader that turns unparseable input into a confident verdict',
        24: 'A diagnostics path that can die instead of degrade',
        25: 'A damage guard not extended to the sibling field the same change added',
        26: 'A value filter that rejects the very values it exists to catch',
        27: 'A length floor counted in bytes where the contract says characters',
        28: 'A stream restorer that skips the final unterminated event',
        29: 'A held join flushed by an unrelated event',
        30: 'A masker that descends deeper than its restorer',
        31: 'A secret file created empty and filled by a second call',
        32: 'A keychain lookup by service alone where the service is shared across items',
        33: 'A byte stripped by one reader and saved back by another writer of the same file',
        34: 'A confident verdict kept for a shape the sibling fix already made uncertain',
        35: 'A fallback home that only some path builders use',
        36: "A fixture whose mode the runner's umask can mask away",
        37: 'A drop-in replacement that ships without the test pinning the old contract',
        38: 'A fixed-port test drawing its number from the ephemeral pool every parallel gate process draws from',
        39: 'A busy check sampled before the racer it guards against can register',
        40: 'A shared file the feature depends on that nothing ever creates',
        41: 'A repair that unlinks the shared file before its replacement exists',
        42: "A store's reader disagreeing with its own writer about the store",
        43: 'A unit test that walks into a background fetch',
        44: 'A sweep that deletes what its walk failed to see',
        45: 'A dangling-link check that reads every stat error as dangling',
        46: 'A command matched by a substring of what ccmorph itself builds',
        47: 'A refusal meant for the launch path, wired into verbs that start no session',
        48: 'A background refresher with no hang deadline that re-runs a cheap check every cycle',
        49: 'Evidence consumed before the decision that needs it, beside a tail window that can skip the line that matters',
        50: 'A verdict line reports ready without testing the thing it vouches for',
        51: 'A stop recorded without waiting for the process to be gone',
        52: 'A two-step migration that ignores the failure between its steps while its readers trust it',
        53: 'A refusal that names the cause but not the repair its channel promises',
        54: 'One table of a set gaining an entry the others miss',
        55: "A wrapper that names its neighbour from the link's directory instead of the script's",
        56: "A formatter's drift the gate never runs",
        57: 'A test whose lens reaches outside the tree it guards',
        58: 'A reader that snapshots the names it opens later, beside a writer that renames between the two',
        59: "A second implementation of a rule the codebase already owns, ported without its owner's edge cases",
        60: 'A fail-closed guard not told about a newly-legitimate path, when the guard matches by destination and the new path shares that exact destination',
        61: 'A change landed with the suite already red, and the gate landed more changes on top of red main',
        62: "A store's naming or identity rule changed under rows already on disk",
        63: "A long-lived supervisor on a one-shot helper's refusal path, or opening a path no run has created yet",
        64: "A test that pins an exact count at a stub shared across tests while an earlier test's killed client can still deliver",
        65: 'A trust boundary crossed on a predictable path in a shared temporary directory',
        66: 'A read-modify-write of shared state shipped without the lock its siblings use',
    },
    'Gate rules': {
        1: 'An override one reader honours and another forgets',
        2: 'A fallback home for private data that no sweeper owns',
        3: 'A suite green on the gate and red on a machine that carries the real tool',
        4: 'A shared resource torn down or doubled on transient evidence, with state files that outlive their owner',
    },
}


def test_a_surviving_kind_keeps_its_number_and_title():
    # A promotion deletes a paragraph — its number becomes a gap — and a new
    # kind is appended above the section's highest number; both pass. A
    # renumbering fails: a survivor moved to another number, survivors shifted
    # down a gap, a retired number reused, or a title rewritten (a case-only
    # wording fix like `claude` -> `Claude` still counts as the same kind).
    if not LEDGER.is_file():
        return  # the location guard fails that tree; a missing file is not a renumber
    live = {}
    for section, _, m, _ in paragraphs():
        if m:
            live.setdefault(section, {})[int(m.group(1) or m.group(2))] = m.group(3).strip()
    problems = []
    for section, recorded in RECORDED.items():
        present = live.get(section, {})
        highest = max(recorded)
        for number, title in recorded.items():
            found = present.get(number)
            if found is not None and found.casefold() == title.casefold():
                continue
            if found is not None:
                problems.append(
                    f"section {section!r} number {number}: recorded title "
                    f"{title!r}, found {found!r} — a recorded number now holds a "
                    'different kind')
                continue
            # Gone from its number: a promotion is the ledger working, but only
            # if the same kind is not sitting at some other number instead.
            moved = sorted(n for n, t in present.items()
                           if t.casefold() == title.casefold())
            if moved:
                problems.append(
                    f"section {section!r} number {moved[0]}: recorded kind "
                    f"{title!r} (number {number}) found at another number")
        for number, title in sorted(present.items()):
            if number not in recorded and number <= highest:
                problems.append(
                    f"section {section!r} number {number}: kind {title!r} fills a "
                    f"number at or below the highest recorded ({highest}) that "
                    'records no kind — a retired number reused')
    for section in live:
        if section not in RECORDED:
            problems.append(
                f"section {section!r}: kind paragraphs outside the two recorded "
                'sections')
    assert not problems, (
        'cause: kind numbers and titles are identity, and the ledger renumbered '
        'or reused them:\n  - ' + '\n  - '.join(problems) + '\nfix: a promoted '
        'kind leaves its number as a gap; a new kind takes the next number above '
        "the section's highest; a surviving kind keeps its number and title. "
        '(GH-916)')


MACOS_RUNNER_MISS = (
    'A macOS CI scheduling change passes a PR gate that never exercises the '
    'affected runner'
)


def caught_kind_numbers():
    """The kind numbers named under `## Caught by checks`, whose identity is not reused."""
    lines = _lines()
    try:
        start = lines.index("## Caught by checks")
    except ValueError:
        return set()
    numbers = set()
    for line in lines[start + 1:]:
        if line.startswith("## "):
            break
        if m := re.match(r"^\s*-\s+kind (\d+):", line):
            numbers.add(int(m.group(1)))
    return numbers


def test_kind_numbers_do_not_reuse_a_caught_kind():
    # REVIEW.md says kind numbers stay identity: a caught kind's paragraph
    # leaves the kinds section for `## Caught by checks`, and its number stays
    # that kind's identity — a new kind takes a number above the section's
    # highest, never a caught kind's number.
    caught = caught_kind_numbers()
    assert caught, (
        'cause: no `- kind N:` line parsed under ## Caught by checks, so this '
        'guard would pass without checking anything. fix: keep each caught '
        'kind as `- kind N: ...` there (or drop this guard with that section).')
    live = {}
    for section, _, m, _ in paragraphs():
        if m and section == 'What failure looks like here':
            live[int(m.group(1) or m.group(2))] = m.group(3).strip()
    clashes = sorted(n for n in live if n in caught)
    assert not clashes, (
        f'cause: kind numbers {clashes} appear both in the failure kinds and in '
        '## Caught by checks, reusing a caught kind number. fix: a new kind '
        "takes the next number above the kinds section's highest; a caught "
        'kind keeps its number as identity and is not reused. (REVIEW.md, '
        'Caught by checks)')


def test_the_macos_runner_contention_miss_is_recorded():
    # GH-2176: the merge gate let a macOS concurrency change land without ever
    # exercising the main-only macOS runner, and its revert had to name the
    # miss in REVIEW.md so a reviewer sees the constraint next time. If the
    # nightly promoter later promotes the kind, its paragraph leaves the kinds
    # section and its number moves to a Gate rules entry naming the kind.
    live = [(int(m.group(1) or m.group(2)), text) for _, _, m, text in paragraphs()
            if m and m.group(3).strip() == MACOS_RUNNER_MISS]
    if live:
        number, text = live[0]
        assert number == 72, (
            f'cause: the macOS runner-contention kind took number {number}; '
            'kind 71 is already a caught kind (router/run_test.go), and caught '
            'kind numbers are not reused. fix: number the new kind 72.')
        assert '1b6cc58d' in text, (
            'cause: the macOS runner-contention kind lost its recorded example '
            'revert 1b6cc58d. fix: keep the example commit in the paragraph.')
        seen = SEEN_STRICT.findall(text)
        assert seen, (
            'cause: the macOS runner-contention kind lost its dated Seen line. '
            'fix: end the paragraph with one `Seen <n>× (<dates>).` line.')
        dates = [d.strip() for d in seen[0][1].split(',')]
        assert '2026-12-27' in dates, (
            'cause: the macOS runner-contention kind lost its initial incident '
            'date 2026-12-27 from its Seen line. fix: Seen lines record '
            'incidents; add dates, never drop them.')
        return
    parts = LEDGER.read_text(encoding='utf-8').split('\n## Gate rules', 1)
    gate = parts[1] if len(parts) > 1 else ''
    assert re.search(r'kind 72\b', gate) or MACOS_RUNNER_MISS in gate, (
        'cause: the macOS runner-contention review miss is recorded neither as '
        'a failure kind in REVIEW.md nor as a promoted Gate rules entry. fix: '
        'record the miss as `**72. ' + MACOS_RUNNER_MISS + '**` above '
        '## Caught by checks (or, once promoted, keep kind 72 named under '
        '## Gate rules). (GH-2176)')
