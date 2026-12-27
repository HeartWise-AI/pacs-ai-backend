"""Pages with one fault in one AI row, which no comparison of a stored page may let through. Same file in PanEcho and EchoAlign."""

import re

ROW = re.compile(r'<tr( class="flag")?><td>(.*?)</td><td class="(num(?: wrap)?)">(.*?)</td></tr>', re.DOTALL)
FRENCH = re.compile(r'<span lang="fr">.*?</span>', re.DOTALL)
REASSURING = [("Flagged", "Not flagged"), ("Signalé", "Non signalé"), ("Moderate / Severe", "None / Trace"), ("Severe", "None"), ("Sévère", "Aucune"),
              ("Severe enlargement", "Normal"), ("Significant AS likely", "No significant AS suspected"), ("Present", "None"), ("Dilated", "Normal")]

KINDS = {"French number", "French sign", "French decimal point", "no French", "English number", "English sign", "English unit", "less than", "margin",
         "no margin", "class", "highlight", "no French label", "labels of two rows", "row in the next section"}


def _english(cell, change):
    """The cell with another English text."""
    cut = cell.find('<span lang="fr">')
    return change(cell) if cut < 0 else change(cell[:cut]) + cell[cut:]


def _values(value):
    """(kind, value) of the faults of one value."""
    french = FRENCH.search(value)
    if french:
        yield "French number", value[:french.start()] + re.sub(r"\d+", lambda number: str(int(number[0]) + 1), french[0], count=1) + value[french.end():]
        yield "French sign", value[:french.start()] + re.sub(r"(?=\d)", "-", french[0], count=1) + value[french.end():]
        yield "French decimal point", value[:french.start()] + re.sub(r"(\d),(\d)", r"\1.\2", french[0], count=1) + value[french.end():]
        yield "no French", value[:french.start()]
    yield "English number", _english(value, lambda text: re.sub(r"\d+", lambda number: str(int(number[0]) + 1), text, count=1))
    yield "English sign", _english(value, lambda text: re.sub(r"(?=\d)", "-", text, count=1))
    yield "less than", value.replace("&lt;", "", 1)
    yield "English unit", _english(value, lambda text: re.sub(r"(\d) (?:%|mmHg|cm/s|cm|mL|m/s)", r"\1 kg", text, count=1))
    yield "margin", re.sub(r"± \d", "± 9", re.sub(r"± 9", "± 8", value, count=1), count=1)
    yield "no margin", re.sub(r" ± [\d.]+", "", value, count=1)
    for word, reassuring in REASSURING:
        if re.search(rf"(?<![\w ]){re.escape(word)}(?! enl)", value):
            yield "class", re.sub(rf"(?<![\w ]){re.escape(word)}(?! enl)", reassuring, value, count=1)


def corrupted(page):
    """(kind of fault, English label of the row, page with the fault) for every AI row and fault."""
    tables = [found.span(1) for found in re.finditer(r'<div class="block ai">.*?<table>(.*?)</table>', page, re.DOTALL)]
    rows = [(index, found) for index, (start, end) in enumerate(tables) for found in ROW.finditer(page, start, end)]
    for place, (table, row) in enumerate(rows):
        def drawn(flag=row[1] or "", label=row[2], css=row[3], value=row[4]):
            return f'<tr{flag}><td>{label}</td><td class="{css}">{value}</td></tr>'

        def with_row(text, start=row.start(), end=row.end()):
            return page[:start] + text + page[end:]

        name = row[2].split(" · ")[0]
        faults = [("highlight", with_row(drawn(flag="" if row[1] else ' class="flag"'))), ("no French label", with_row(drawn(label=name)))]
        faults += [(kind, with_row(drawn(value=value))) for kind, value in _values(row[4])]
        if place + 1 < len(rows):
            after, other = rows[place + 1]
            between = page[row.end():other.start()]
            swapped = [f'<tr{a[1] or ""}><td>{b[2]}</td><td class="{a[3]}">{a[4]}</td></tr>' for a, b in ((row, other), (other, row))]
            faults.append(("labels of two rows", with_row(swapped[0] + between + swapped[1], end=other.end())))
            if after != table:
                faults.append(("row in the next section", with_row(between + row[0], end=other.start())))
        yield from ((kind, name, text) for kind, text in faults if text != page)
