"""The page of a stored result, compared with the one its version drew: the AI rows have other words since 1.3.4 / 0.1.14. Same file in
PanEcho and EchoAlign."""

import html
import re


def outside_the_ai_tables(page):
    """The page without what 1.3.4 / 0.1.14 say in other words (tests/test_page_words.py): the rows of the AI tables and the style of a row that wraps."""
    tables = re.sub(r'(<div class="block ai">.*?<table>).*?(</table>)', r"\1\2", page, flags=re.DOTALL)
    return tables.replace("  td.wrap { white-space: normal; }\n", "")


def numbers_and_highlights(page):
    """What the rows of the AI tables give in digits, in English, and which of them are highlighted."""
    tables = "".join(re.findall(r'<div class="block ai">.*?<table>(.*?)</table>', page, re.DOTALL))
    english = re.sub(r'<span lang="fr">.*?</span>', "", tables, flags=re.DOTALL)
    english = re.sub(r" ± [\d.]+", "", english)  # the margin has more decimals since #933
    english = re.sub(r">[01]\.0</td>", "></td>", english)  # a yes/no output, by its class
    return [(bool(flag), re.findall(r"\d+(?:\.\d+)?", html.unescape(row))) for flag, row in re.findall(r'<tr( class="flag")?>(.*?)</tr>', english, re.DOTALL)]


def french_texts(page):
    """The text of every element in French."""
    return [html.unescape(re.sub(r"<[^>]+>", " ", text)) for _tag, text in re.findall(r'<(\w+)[^>]* lang="fr"[^>]*>(.*?)</\1>', page, re.DOTALL)]


def decimal_points(page):
    """The French texts with a digit, a point and a digit, outside a web address or the version of the thresholds."""
    kept = [re.sub(r"https?://\S+|arXiv:\S+|\d{4}-\d\d-\d\d\.\d+", "", text) for text in french_texts(page)]
    return [text for text in kept if re.search(r"\d\.\d", text)]


def same_but_for_the_words(page, before):
    return outside_the_ai_tables(page) == outside_the_ai_tables(before) and numbers_and_highlights(page) == numbers_and_highlights(before)
