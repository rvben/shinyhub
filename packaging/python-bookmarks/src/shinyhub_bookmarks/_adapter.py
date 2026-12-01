from __future__ import annotations

import asyncio
import copy
import logging
import re
import secrets
from collections.abc import Callable, Iterable, Mapping, Sequence
from contextvars import ContextVar
from dataclasses import dataclass
from typing import Any, Protocol

from ._restore import MISSING, Adjustment, ChoiceRestore, resolve_choice, values_equal

PROTOCOL_VERSION = 1
REQUEST_INPUT_ID = ".shinyhub_bookmark_request"
DISCOVER_INPUT_ID = ".shinyhub_bookmark_discover"
BROWSER_REVISION_INPUT_ID = ".shinyhub_bookmark_browser_revision"
SYNC_ACK_INPUT_ID = ".shinyhub_bookmark_sync_ack"
CAPABILITIES_MESSAGE = "shinyhub-bookmark-capabilities"
RESULT_MESSAGE = "shinyhub-bookmark-result"
ERROR_MESSAGE = "shinyhub-bookmark-error"
DEFAULT_MAX_URL_LENGTH = 8_192
MAX_ADJUSTMENTS = 20
MAX_UNKNOWN_DETAILS = 3
MAX_UNKNOWN_LABEL_LENGTH = 120
MAX_UNKNOWN_VALUE_LENGTH = 240
REGISTRATION_MARKER = "_shinyhub_bookmarks_registration"
AUTO_SYNC_TIMEOUT_SECONDS = 2.0
MANUAL_REQUEST_TIMEOUT_SECONDS = 6.0

logger = logging.getLogger(__name__)

Formatter = Callable[[Any], str]
Normalizer = Callable[[Any], Any]
InclusionPredicate = Callable[[Mapping[str, Any]], bool]


@dataclass(frozen=True, slots=True)
class Field:
    """A Shiny input that visitors may include in a bookmark.

    ``baseline`` defines the value omitted from the live URL. When it is
    omitted, the first materialized value on a clean page becomes the baseline.
    A restore fallback remains independent from this value.

    ``include_when`` receives a snapshot of the registered inputs named in
    ``depends_on``. An active conditional field and its dependencies are saved
    together. Conditional fields do not use baseline comparison.
    """

    label: str
    formatter: Formatter | None = None
    restore: ChoiceRestore | None = None
    renamed_from: Mapping[str, str] | None = None
    normalizer: Normalizer | None = None
    baseline: Any = MISSING
    include_when: InclusionPredicate | None = None
    depends_on: tuple[str, ...] = ()

    def __post_init__(self) -> None:
        if not isinstance(self.label, str) or not self.label.strip():
            raise ValueError("Field labels must be non-empty strings")
        if self.normalizer is not None and not callable(self.normalizer):
            raise TypeError("Field normalizer must be callable")
        if self.include_when is not None and not callable(self.include_when):
            raise TypeError("Field include_when must be callable")
        if not isinstance(self.depends_on, tuple) or any(
            not isinstance(name, str) or not name for name in self.depends_on
        ):
            raise TypeError("Field depends_on must be a tuple of input IDs")
        if bool(self.depends_on) != (self.include_when is not None):
            raise ValueError("Field include_when and depends_on must be set together")
        if len(set(self.depends_on)) != len(self.depends_on):
            raise ValueError("Field depends_on must contain unique input IDs")
        if self.include_when is not None and self.baseline is not MISSING:
            raise ValueError("A conditional bookmark field cannot declare a baseline")
        if self.restore is not None and not isinstance(self.restore, ChoiceRestore):
            raise TypeError("Field restore must be a ChoiceRestore")
        if self.renamed_from is not None:
            if not isinstance(self.renamed_from, Mapping):
                raise TypeError("Field renamed_from must be a mapping")
            for input_id, label in self.renamed_from.items():
                if (
                    not isinstance(input_id, str)
                    or not input_id
                    or input_id.startswith(".")
                ):
                    raise ValueError(
                        "Renamed bookmark field IDs must be public input IDs"
                    )
                if not isinstance(label, str) or not label.strip():
                    raise ValueError(
                        "Renamed bookmark field labels must be non-empty strings"
                    )
            if self.renamed_from and self.restore is None:
                raise ValueError("Field renamed_from requires a ChoiceRestore policy")


@dataclass(frozen=True, slots=True)
class _RegisteredField:
    input_id: str
    resolved_id: str
    label: str
    formatter: Formatter | None
    normalizer: Normalizer | None
    restore: ChoiceRestore | None
    renamed_from: Mapping[str, str]
    baseline: Any
    include_when: InclusionPredicate | None
    depends_on: tuple[str, ...]


class _Bookmark(Protocol):
    store: str
    exclude: list[str]

    async def get_bookmark_url(self) -> str | None: ...

    def on_bookmark(self, callback: Callable[[Any], Any]) -> Any: ...

    def on_restore(self, callback: Callable[[Any], Any]) -> Any: ...


@dataclass(slots=True)
class Registration:
    """A live adapter registration, returned mainly for tests and diagnostics."""

    fields: tuple[_RegisteredField, ...]
    max_url_length: int
    adjustments: tuple[Adjustment, ...] = ()


def _normalise_fields(
    fields: Mapping[str, Field | str] | Iterable[tuple[str, Field | str]],
    *,
    resolve: Callable[[str], str],
) -> tuple[_RegisteredField, ...]:
    items = fields.items() if isinstance(fields, Mapping) else fields
    result: list[_RegisteredField] = []
    seen: set[str] = set()
    for raw_id, raw_field in items:
        input_id = str(raw_id).strip()
        if not input_id or input_id.startswith("."):
            raise ValueError("Bookmark field IDs must be non-empty public input IDs")
        field = Field(raw_field) if isinstance(raw_field, str) else raw_field
        if not isinstance(field, Field):
            raise TypeError(
                f"Bookmark field {input_id!r} must be a Field or label string"
            )
        resolved_id = str(resolve(input_id))
        if resolved_id in seen:
            raise ValueError(
                f"Bookmark field {input_id!r} resolves to a duplicate input ID"
            )
        seen.add(resolved_id)
        result.append(
            _RegisteredField(
                input_id=input_id,
                resolved_id=resolved_id,
                label=field.label.strip(),
                formatter=field.formatter,
                normalizer=field.normalizer,
                restore=field.restore,
                renamed_from=dict(field.renamed_from or {}),
                baseline=field.baseline,
                include_when=field.include_when,
                depends_on=field.depends_on,
            )
        )
    if not result:
        raise ValueError("Register at least one bookmark field")
    current_ids = {field.input_id for field in result}
    driver_ids = {field.input_id for field in result if field.include_when is None}
    old_ids: set[str] = set()
    for field in result:
        for driver in field.depends_on:
            if driver not in driver_ids:
                raise ValueError(
                    f"Bookmark field {field.input_id!r} depends on {driver!r}; "
                    "dependencies must be registered unconditional fields"
                )
        for old_id in field.renamed_from:
            if old_id in current_ids or old_id in old_ids:
                raise ValueError(f"Renamed bookmark field {old_id!r} is ambiguous")
            old_ids.add(old_id)
    return tuple(result)


@dataclass(frozen=True, slots=True)
class _BookmarkRequest:
    selected: tuple[str, ...]
    snapshot: dict[str, Any] | None = None
    required: frozenset[str] = frozenset()


def _display_value(value: Any, formatter: Formatter | None) -> str:
    if formatter is not None:
        return str(formatter(value))
    if value is None:
        return "Not set"
    if isinstance(value, bool):
        return "On" if value else "Off"
    if isinstance(value, (list, tuple, set, frozenset)):
        values = [str(item) for item in value]
        if not values:
            return "None"
        return ", ".join(values)
    if isinstance(value, Mapping):
        return f"{len(value)} selected"
    text = str(value).strip()
    return text if text else "Not set"


def _safe_display_value(value: Any, formatter: Formatter | None) -> str:
    try:
        return _display_value(value, formatter)
    except Exception:
        return _display_value(value, None)


def _field_values_equal(field: _RegisteredField, left: Any, right: Any) -> bool:
    if field.normalizer is not None:
        try:
            left = field.normalizer(left)
            right = field.normalizer(right)
        except Exception:
            return False
    return values_equal(left, right)


def _baseline_value(field: _RegisteredField, value: Any) -> Any:
    """Normalize and snapshot a baseline so later mutation cannot move it."""

    if field.normalizer is not None:
        try:
            value = field.normalizer(value)
        except Exception as error:
            raise ValueError(
                f"Bookmark field {field.input_id!r} could not normalize its baseline"
            ) from error

    try:
        return copy.deepcopy(value)
    except Exception as error:
        raise TypeError(
            f"Bookmark field {field.input_id!r} baseline must be safely copyable; "
            "provide an idempotent normalizer that returns a copyable value"
        ) from error


def _bounded_untrusted_display(value: Any, limit: int) -> str:
    text = _safe_display_value(value, None)
    printable = "".join(
        character if character.isprintable() else " " for character in text
    )
    cleaned = " ".join(printable.split()) or "Not set"
    return cleaned if len(cleaned) <= limit else cleaned[: limit - 1] + "…"


def _restored_value(
    state_input: Mapping[str, Any], field: _RegisteredField
) -> tuple[str, str, Any] | None:
    if field.input_id in state_input:
        return field.input_id, field.label, state_input[field.input_id]
    for old_id, old_label in field.renamed_from.items():
        if old_id in state_input:
            return old_id, old_label, state_input[old_id]
    return None


def _restore_adjustments(
    *,
    state_input: Mapping[str, Any],
    registered: Sequence[_RegisteredField],
    current_values: Mapping[str, Any],
    legacy_fields: Mapping[str, str],
) -> tuple[tuple[Adjustment, ...], dict[str, Any]]:
    adjustments: list[Adjustment] = []
    updates: dict[str, Any] = {}
    claimed = {
        input_id
        for field in registered
        for input_id in (field.input_id, field.resolved_id)
    }
    for field in registered:
        claimed.update(field.renamed_from)
        if field.input_id not in current_values:
            # A registered dynamic input can materialize after the restore hook.
            # Shiny still owns its native restoration; defer helper validation.
            continue
        restored = _restored_value(state_input, field)
        if restored is None:
            continue
        source_id, source_label, saved = restored
        current = current_values[field.input_id]
        target = current
        kind: str | None = None
        if field.restore is not None:
            resolution = resolve_choice(
                field.restore,
                saved,
                current,
                equal=lambda left, right: _field_values_equal(field, left, right),
            )
            target = resolution.value
            kind = resolution.kind
        elif not _field_values_equal(field, saved, current):
            kind = "fallback"

        renamed = source_id != field.input_id
        if (
            not _field_values_equal(field, target, current)
            and field.restore is not None
        ):
            updates[field.input_id] = target
        if kind or renamed:
            adjustments.append(
                Adjustment(
                    kind=kind or "renamed",  # type: ignore[arg-type]
                    label=field.label,
                    previous=_safe_display_value(saved, field.formatter),
                    current=_safe_display_value(target, field.formatter),
                    source_label=source_label if renamed else "",
                )
            )

    for old_id, old_label in legacy_fields.items():
        was_claimed = old_id in claimed
        claimed.add(old_id)
        if was_claimed or old_id not in state_input:
            continue
        adjustments.append(
            Adjustment(
                kind="removed",
                label=old_label,
                previous=_safe_display_value(state_input[old_id], None),
                current="Ignored",
            )
        )

    unknown_inputs = [
        (input_id, state_input[input_id])
        for input_id in state_input
        if isinstance(input_id, str)
        and input_id
        and not input_id.startswith(".")
        and not input_id.startswith("clientdata_")
        and input_id not in claimed
    ]
    if unknown_inputs:
        visible_unknowns = unknown_inputs[:MAX_UNKNOWN_DETAILS]
        hidden_unknowns = len(unknown_inputs) - len(visible_unknowns)
        reserved = len(visible_unknowns) + (1 if hidden_unknowns else 0)
        adjustments = adjustments[: MAX_ADJUSTMENTS - reserved]
        for input_id, saved in visible_unknowns:
            adjustments.append(
                Adjustment(
                    kind="unknown",
                    label=_bounded_untrusted_display(
                        input_id, MAX_UNKNOWN_LABEL_LENGTH
                    ),
                    previous=_bounded_untrusted_display(
                        saved, MAX_UNKNOWN_VALUE_LENGTH
                    ),
                    current="Ignored",
                )
            )
        if hidden_unknowns:
            noun = "setting" if hidden_unknowns == 1 else "settings"
            adjustments.append(
                Adjustment(
                    kind="unknown_summary",
                    label=f"{hidden_unknowns} more unrecognized saved {noun}",
                    current="Ignored for safety",
                )
            )

    return tuple(adjustments[:MAX_ADJUSTMENTS]), updates


def _apply_choice_update(session: Any, field: _RegisteredField, value: Any) -> None:
    if field.restore is None:
        return
    from shiny import ui
    from shiny.module import ResolvedId

    input_id = ResolvedId(field.resolved_id)

    if field.restore.control == "selectize":
        ui.update_selectize(input_id, selected=value, session=session)
    elif field.restore.control == "radio":
        ui.update_radio_buttons(input_id, selected=value, session=session)
    else:
        ui.update_select(input_id, selected=value, session=session)


def _known_input_ids(inputs: Any) -> set[str]:
    """Return Shiny's current input IDs through its public ``dir(input)`` view."""

    return {
        name
        for name in dir(inputs)
        # Shiny serializes dot-prefixed inputs too; only client metadata is skipped.
        if name and not name.startswith(".clientdata_")
    }


class _SelectionError(ValueError):
    """A rejected bookmark selection, naming the field IDs it concerns.

    ``loading`` marks a field whose place in the view is not settled yet, as
    opposed to one the view no longer offers, so the switcher can say so.
    """

    def __init__(
        self, message: str, fields: Iterable[str] = (), *, loading: bool = False
    ) -> None:
        super().__init__(message)
        self.fields = tuple(sorted(set(fields)))
        self.loading = loading and bool(self.fields)


def _error_fields(error: ValueError) -> dict[str, Any]:
    fields = getattr(error, "fields", ())
    if not fields:
        return {}
    payload: dict[str, Any] = {"fields": list(fields)}
    if getattr(error, "loading", False):
        payload["reason"] = "loading"
    return payload


def _selection_from_request(
    request: object, registered_ids: set[str], *, allow_empty: bool = False
) -> tuple[str, tuple[str, ...]]:
    if not isinstance(request, Mapping):
        raise ValueError("The bookmark request is not an object")
    request_id = request.get("requestId")
    include = request.get("include")
    version = request.get("version")
    if not isinstance(request_id, str) or not request_id or len(request_id) > 128:
        raise ValueError("The bookmark request ID is invalid")
    if version != PROTOCOL_VERSION:
        raise ValueError("The bookmark protocol version is unsupported")
    if not isinstance(include, Sequence) or isinstance(include, (str, bytes)):
        raise ValueError("The bookmark selection is invalid")
    selected: list[str] = []
    seen: set[str] = set()
    for raw_id in include:
        if (
            not isinstance(raw_id, str)
            or raw_id not in registered_ids
            or raw_id in seen
        ):
            raise _SelectionError(
                "The bookmark selection contains an unknown field",
                (raw_id,) if isinstance(raw_id, str) and len(raw_id) <= 128 else (),
            )
        selected.append(raw_id)
        seen.add(raw_id)
    if not selected and not allow_empty:
        raise ValueError("Select at least one field")
    return request_id, tuple(selected)


_READABLE_QUERY_ESCAPE = re.compile(r"%(2[Cc]|3[Aa])")


def _readable_query(url: str) -> str:
    """Show ``,`` and ``:`` unescaped in the query of a Shiny bookmark URL.

    Shiny percent-encodes every JSON delimiter. Shiny restores with
    ``parse_qsl``, which decodes these two characters the same whether escaped
    or not, and neither separates or terminates a query. ``"``, ``[`` and ``]``
    stay escaped: browsers re-escape ``"`` in the address bar anyway, and a raw
    quote or bracket in a copied link cuts it short in many chat, mail and
    Markdown linkifiers. The path and fragment are left untouched.
    """

    base, separator, rest = url.partition("?")
    if not separator:
        return url
    query, hash_mark, fragment = rest.partition("#")
    query = _READABLE_QUERY_ESCAPE.sub(lambda m: chr(int(m.group(1), 16)), query)
    return base + separator + query + hash_mark + fragment


async def _create_url(
    *,
    bookmark: _Bookmark,
    max_url_length: int,
) -> str:
    url = await bookmark.get_bookmark_url()
    if not isinstance(url, str) or not url:
        raise RuntimeError("Shiny did not return a bookmark URL")
    url = _readable_query(url)
    if len(url) > max_url_length:
        raise OverflowError("The bookmark URL exceeds the configured limit")
    return url


def _selection_exclusions(
    original: Sequence[str], known_inputs: set[str], selected: Sequence[str]
) -> list[str]:
    selected_ids = set(selected)
    return sorted(
        set(original)
        .difference(selected_ids)
        .union(
            known_inputs.difference(selected_ids),
            {REQUEST_INPUT_ID, DISCOVER_INPUT_ID, SYNC_ACK_INPUT_ID, BROWSER_REVISION_INPUT_ID},
        )
    )


def register(
    *,
    session: Any,
    input: Any,
    fields: Mapping[str, Field | str] | Iterable[tuple[str, Field | str]],
    max_url_length: int = DEFAULT_MAX_URL_LENGTH,
    legacy_fields: Mapping[str, str] | None = None,
    commit: Callable[[], Any] | None = None,
) -> Registration:
    """Expose selected Shiny inputs to ShinyHub's durable view-link controls.

    The app must use ``App(..., bookmark_store="url")`` and include
    :func:`bookmarking_dependency` in its UI. The browser-local ShinyHub
    switcher receives registered display values and generated URLs. Registered
    input changes keep the current address synchronized. With ``commit=input.apply``,
    registered values are captured initially and whenever Apply changes; draft
    edits leave the URL and saved status unchanged. ShinyHub has no
    dedicated bookmark-state API or store; the state travels in Shiny's URL.
    """

    if commit is not None and not callable(commit):
        raise TypeError("commit must be a direct Shiny input, such as input.apply")

    bookmark = session.bookmark
    if getattr(bookmark, "store", None) != "url":
        raise ValueError('ShinyHub bookmarks require App(..., bookmark_store="url")')
    if getattr(bookmark, REGISTRATION_MARKER, None) is not None:
        raise RuntimeError("Register ShinyHub bookmarks only once per session")
    resolve = getattr(session, "ns", lambda value: value)
    namespace_probe = "__shinyhub_namespace_probe"
    if str(resolve(namespace_probe)) != namespace_probe:
        raise ValueError(
            "Register ShinyHub bookmarks from the top-level server session; "
            "register module inputs there by their resolved IDs"
        )
    if not isinstance(max_url_length, int) or max_url_length < 1_024:
        raise ValueError("max_url_length must be an integer of at least 1024")
    if legacy_fields is None:
        legacy_fields = {}
    if not isinstance(legacy_fields, Mapping):
        raise TypeError("legacy_fields must be a mapping")
    for old_id, old_label in legacy_fields.items():
        if not isinstance(old_id, str) or not old_id or old_id.startswith("."):
            raise ValueError("Legacy bookmark field IDs must be public input IDs")
        if not isinstance(old_label, str) or not old_label.strip():
            raise ValueError("Legacy bookmark field labels must be non-empty strings")

    registered = _normalise_fields(fields, resolve=lambda value: value)
    explicit_baseline_ids = {
        field.input_id for field in registered if field.baseline is not MISSING
    }
    baseline_values = {
        field.input_id: _baseline_value(field, field.baseline)
        for field in registered
        if field.baseline is not MISSING
    }
    registration = Registration(registered, max_url_length)
    resolved_ids = {field.resolved_id for field in registered}
    conditional_fields = tuple(
        field for field in registered if field.include_when is not None
    )
    unconditional_fields = tuple(
        field for field in registered if field.include_when is None
    )
    conditional_ids = {field.resolved_id for field in conditional_fields}
    by_id = {field.input_id: field for field in registered}
    driver_ids = {name for field in conditional_fields for name in field.depends_on}
    conditional_snapshot_ids = driver_ids | {
        field.input_id for field in conditional_fields
    }
    # Direct reactive inputs retain their identity, allowing the bridge to mark
    # an Apply event pending before its server-side capture has completed.
    commit_ids = (
        sorted(name for name in _known_input_ids(input) if input[name] is commit)
        if commit is not None
        else []
    )
    if commit is not None and not commit_ids:
        raise ValueError("commit must be a direct Shiny input, such as input.apply")
    setattr(bookmark, REGISTRATION_MARKER, registration)
    lock = asyncio.Lock()
    restored_overrides: dict[str, Any] = {}
    bookmark_request: ContextVar[_BookmarkRequest | None] = ContextVar(
        "shinyhub_bookmark_request", default=None
    )
    # Revisions count from zero in each Shiny session. A reconnect gives the
    # same page a new session, so the browser needs this token to tell a
    # restarted count apart from a stale message.
    sync_session = secrets.token_hex(12)
    capability_revision = 0
    acknowledged_revision = 0
    initial_capabilities_observed = False
    preserved_restored_fields: set[str] = set()
    conservative_fields: set[str] = set()
    restored_field_ids: set[str] = set()
    pending_restored_inputs: dict[str, dict[str, Any]] = {}
    restored_driver_values: dict[str, Any] = {}
    validated_baseline_ids: set[str] = set()
    warned_predicates: set[str] = set()
    restore_inspected = False

    from shiny import reactive
    from shiny.module import ResolvedId
    from shiny.types import SilentException

    def read_live_values(only: set[str] | None = None) -> dict[str, Any]:
        values: dict[str, Any] = {}
        for field in registered:
            if only is not None and field.input_id not in only:
                continue
            try:
                values[field.input_id] = input[ResolvedId(field.resolved_id)]()
            except SilentException:
                # Keep the dependency registered, but do not mistake an input
                # that has not materialized yet for an intentional None value.
                continue
        return values

    committed = reactive.Value()
    committed_initialized = False

    def capture_committed_values(initial_fields: set[str] | None = None) -> None:
        values = copy.deepcopy(read_live_values(initial_fields))
        if initial_fields is not None:
            values = {**committed.get(), **values}
        committed.set(values)

    if commit is not None:

        @reactive.effect(priority=100)
        @reactive.event(commit, ignore_none=False)
        def _capture_committed_values() -> None:
            capture_committed_values()

    def read_current_values() -> dict[str, Any]:
        if commit is None:
            return read_live_values()
        # Keep the snapshot dependency even during initialization. Restore
        # corrections must be acknowledged before drafts become isolated.
        captured = committed.get() if committed.is_set() else None
        if not committed_initialized or captured is None:
            return read_live_values()
        values = copy.deepcopy(captured)
        missing = {field.input_id for field in registered} - values.keys()
        # Dynamically rendered fields acquire an initial committed value when
        # they first materialize. Existing fields keep their captured values.
        if missing:
            values.update(read_live_values(missing))
        return values

    def capture_observed_baseline(field: _RegisteredField, value: Any) -> None:
        try:
            baseline_values[field.input_id] = _baseline_value(field, value)
        except (TypeError, ValueError):
            baseline_values.pop(field.input_id, None)
            conservative_fields.add(field.input_id)
            logger.warning(
                "Bookmark field %r has no safely comparable baseline; "
                "keeping it in live URLs",
                field.resolved_id,
            )
        else:
            conservative_fields.discard(field.input_id)

    def validate_declared_baseline(field: _RegisteredField, current: Any) -> None:
        if field.input_id in validated_baseline_ids:
            return
        validated_baseline_ids.add(field.input_id)
        if _field_values_equal(field, current, baseline_values[field.input_id]):
            return
        logger.warning(
            "Bookmark field %r baseline does not match its value after restore; "
            "keeping the current value in live URLs until it reaches the baseline",
            field.resolved_id,
        )

    def inspect_clean_values(current_values: Mapping[str, Any]) -> None:
        for field in registered:
            if field.input_id not in current_values or field.include_when is not None:
                continue
            if field.input_id in explicit_baseline_ids:
                validate_declared_baseline(field, current_values[field.input_id])
            elif field.input_id not in baseline_values:
                capture_observed_baseline(field, current_values[field.input_id])

    def process_pending_restores(
        current_values: Mapping[str, Any], fields: Iterable[_RegisteredField]
    ) -> None:
        for field in fields:
            pending = pending_restored_inputs.get(field.input_id)
            if pending is None or field.input_id not in current_values:
                continue
            adjustments, updates = _restore_adjustments(
                state_input=pending,
                registered=(field,),
                current_values=current_values,
                legacy_fields={},
            )
            pending_restored_inputs.pop(field.input_id, None)
            registration.adjustments = tuple(
                (*registration.adjustments, *adjustments)[:MAX_ADJUSTMENTS]
            )
            restored_overrides.update(updates)
            if field.input_id in updates:
                _apply_choice_update(session, field, updates[field.input_id])

    def evaluate_inclusion(field: _RegisteredField, values: Mapping[str, Any]) -> bool:
        predicate = field.include_when
        assert predicate is not None
        try:
            dependencies = copy.deepcopy(
                {name: values[name] for name in field.depends_on}
            )
            include = predicate(dependencies)
            if type(include) is not bool:
                raise TypeError("Field include_when must return a bool")
        except Exception:  # noqa: BLE001 - App predicates may raise any application error.
            # Retain the field when its policy cannot be evaluated safely.
            if field.input_id not in warned_predicates:
                warned_predicates.add(field.input_id)
                logger.warning(
                    "Bookmark field %r inclusion predicate failed; keeping the field",
                    field.resolved_id,
                )
            return True
        return include

    def conditional_inclusion(values: Mapping[str, Any]) -> dict[str, bool | None]:
        inclusion: dict[str, bool | None] = {}
        for field in conditional_fields:
            if any(
                name not in values
                or name in pending_restored_inputs
                or name in restored_overrides
                for name in field.depends_on
            ):
                inclusion[field.input_id] = None
                continue
            inclusion[field.input_id] = evaluate_inclusion(field, values)
        return inclusion

    def saved_view_may_need_field(
        field: _RegisteredField, current_values: Mapping[str, Any]
    ) -> bool:
        saved = {}
        for name in field.depends_on:
            current = current_values[name]
            old = restored_driver_values.get(name, current)
            if _field_values_equal(by_id[name], current, old):
                saved[name] = current
            elif type(old) is type(current) and type(old) in (str, bool, int, float):
                # The saved scalar has the same type as the app's input.
                saved[name] = old
            else:
                # A raw transport value may require conversion before it can
                # be compared by the app's predicate.
                return True
        return evaluate_inclusion(field, saved)

    def sync_is_ready(
        values: Mapping[str, Any], inclusion: Mapping[str, bool | None]
    ) -> bool:
        return (
            restore_inspected
            and not pending_restored_inputs
            and not restored_overrides
            and all(
                (include is not None or name not in values)
                and (include is not True or name in values)
                for name, include in inclusion.items()
            )
        )

    def select_request_fields(
        selected: Sequence[str], automatic: bool, expected_conditional: object
    ) -> _BookmarkRequest:
        if not conditional_fields:
            return _BookmarkRequest(tuple(selected))

        with reactive.isolate():
            snapshot = {**read_current_values(), **restored_overrides}
        inclusion = conditional_inclusion(snapshot)
        if automatic and not sync_is_ready(snapshot, inclusion):
            raise ValueError("The bookmarked view is still loading.")

        active_ids = {
            field.resolved_id
            for field in conditional_fields
            if inclusion[field.input_id] is True
            and field.input_id in snapshot
            and field.input_id not in pending_restored_inputs
        }
        selection_changed = (
            "The available bookmark fields changed. Review the selection and try again."
        )
        if (
            not automatic
            and expected_conditional is not None
            and (
                not isinstance(expected_conditional, Sequence)
                or isinstance(expected_conditional, (str, bytes))
                or len(expected_conditional) != len(active_ids)
                or not all(isinstance(value, str) for value in expected_conditional)
                or set(expected_conditional) != active_ids
            )
        ):
            well_formed = (
                isinstance(expected_conditional, Sequence)
                and not isinstance(expected_conditional, (str, bytes))
                and all(isinstance(value, str) for value in expected_conditional)
            )
            differing = (
                set(expected_conditional) ^ active_ids if well_formed else set()
            )
            # Like a selected field below: one the visitor saw that is inactive
            # without its policy excluding it is a view still settling. A field
            # the visitor never saw, or one its policy dropped, changed.
            inclusion_by_resolved = {
                field.resolved_id: inclusion[field.input_id]
                for field in conditional_fields
            }
            raise _SelectionError(
                selection_changed,
                differing,
                loading=not restore_inspected
                or all(
                    resolved_id not in active_ids
                    and inclusion_by_resolved.get(resolved_id, False) is not False
                    for resolved_id in differing
                ),
            )
        selected_ids = set(selected)
        required_ids: set[str] = set()
        for field in conditional_fields:
            active = field.resolved_id in active_ids
            if (
                not automatic
                and field.resolved_id in selected_ids
                and (not active or not restore_inspected)
            ):
                # Inactive because its policy excluded it means the view
                # dropped it; anything else is a view still settling.
                raise _SelectionError(
                    selection_changed,
                    (field.resolved_id,),
                    loading=not restore_inspected
                    or inclusion[field.input_id] is not False,
                )
            if (
                not automatic
                and not active
                and inclusion[field.input_id] is not False
                and any(
                    by_id[name].resolved_id in selected_ids for name in field.depends_on
                )
            ):
                raise _SelectionError(
                    "The bookmarked view is still loading.",
                    (field.resolved_id,),
                    loading=True,
                )
            if not active:
                selected_ids.discard(field.resolved_id)
            elif automatic or field.resolved_id in selected_ids:
                required_ids.add(field.resolved_id)
                required_ids.update(
                    by_id[name].resolved_id for name in field.depends_on
                )
        selected_ids.update(required_ids)
        return _BookmarkRequest(tuple(selected_ids), snapshot, frozenset(required_ids))

    async def publish_capabilities() -> None:
        nonlocal committed_initialized
        values = []
        current_values = read_current_values()
        process_pending_restores(current_values, unconditional_fields)
        for field in registered:
            if field.input_id not in current_values:
                continue
            current = current_values[field.input_id]
            if field.input_id in restored_overrides:
                restored = restored_overrides[field.input_id]
                if _field_values_equal(field, current, restored):
                    restored_overrides.pop(field.input_id, None)
                else:
                    current = restored
            current_values[field.input_id] = current
        inclusion = (
            conditional_inclusion(current_values)
            if restore_inspected
            else dict.fromkeys(field.input_id for field in conditional_fields)
        )
        for field in conditional_fields:
            if (
                field.input_id not in pending_restored_inputs
                or inclusion[field.input_id] is not False
            ):
                continue
            # A fallback can be temporary. Omit dates once both the current
            # and saved view are known to work without them.
            if not saved_view_may_need_field(field, current_values):
                pending_restored_inputs.pop(field.input_id)
        process_pending_restores(
            current_values,
            (
                field
                for field in conditional_fields
                if inclusion[field.input_id] is True
            ),
        )
        for field in registered:
            name = field.input_id
            if name not in current_values or not inclusion.get(name, True):
                continue
            current = restored_overrides.get(name, current_values[name])
            values.append(
                {
                    "id": field.resolved_id,
                    "label": field.label,
                    "value": _safe_display_value(current, field.formatter),
                    **(
                        {
                            "requires": [
                                by_id[name].resolved_id for name in field.depends_on
                            ]
                        }
                        if field.depends_on
                        else {}
                    ),
                }
            )
        if restore_inspected:
            for field in registered:
                if field.input_id not in current_values:
                    continue
                if (
                    field.input_id in explicit_baseline_ids
                    and field.input_id not in restored_field_ids
                ):
                    validate_declared_baseline(field, current_values[field.input_id])
        sync_fields: set[str] = set()
        for field in registered:
            if field.input_id not in current_values:
                continue
            if field.include_when is not None:
                if inclusion[field.input_id] is True:
                    sync_fields.add(field.resolved_id)
                    sync_fields.update(
                        by_id[name].resolved_id for name in field.depends_on
                    )
                continue
            current = current_values[field.input_id]
            if field.input_id in baseline_values:
                if not _field_values_equal(
                    field, current, baseline_values[field.input_id]
                ):
                    sync_fields.add(field.resolved_id)
            elif (
                field.input_id in preserved_restored_fields
                or field.input_id in conservative_fields
            ):
                # Without a baseline, dropping state restored from an existing
                # URL would make a later refresh lose part of the current view.
                sync_fields.add(field.resolved_id)
            elif restore_inspected:
                # Do not learn from the first reactive effect: Shiny may already
                # have applied URL state before the restore hook identifies it.
                capture_observed_baseline(field, current)
        if (
            commit is not None
            and not committed_initialized
            and restore_inspected
            and not pending_restored_inputs
            and not restored_overrides
        ):
            capture_committed_values()
            committed_initialized = True
        elif (
            commit is not None
            and committed_initialized
            and not restored_overrides
            and not pending_restored_inputs
        ):
            missing = current_values.keys() - committed.get().keys()
            if missing:
                capture_committed_values(set(missing))

        browser_revision_read_failed = False
        try:
            observed_browser_revision = input[BROWSER_REVISION_INPUT_ID]()
        except Exception:
            browser_revision_read_failed = True
            observed_browser_revision = 0
        if (
            not isinstance(observed_browser_revision, int)
            or isinstance(observed_browser_revision, bool)
            or observed_browser_revision < 0
        ):
            observed_browser_revision = 0
        await session.send_custom_message(
            CAPABILITIES_MESSAGE,
            {
                "version": PROTOCOL_VERSION,
                "store": "url",
                "session": sync_session,
                "autoSync": capability_revision > acknowledged_revision,
                "syncRevision": capability_revision,
                "syncFields": [
                    field.resolved_id
                    for field in registered
                    if field.resolved_id in sync_fields
                ],
                "pendingSync": True,
                **(
                    {}
                    if browser_revision_read_failed
                    else {"observedBrowserRevision": observed_browser_revision}
                ),
                "syncReady": sync_is_ready(current_values, inclusion),
                "registeredInputs": sorted(resolved_ids)
                if commit is None
                else commit_ids,
                "fields": values,
                **(
                    {
                        "conditionalFields": [
                            value["id"] for value in values if "requires" in value
                        ]
                    }
                    if conditional_fields
                    else {}
                ),
                "adjustments": [item.as_message() for item in registration.adjustments],
            },
        )

    @bookmark.on_bookmark
    async def _scope_selected_fields(state: Any) -> None:
        request = bookmark_request.get()
        if request is not None:
            state.exclude[:] = _selection_exclusions(
                state.exclude, _known_input_ids(input), request.selected
            )
        captured = request.snapshot if request is not None else None
        if captured is None and commit is not None:
            with reactive.isolate():
                captured = copy.deepcopy(
                    committed.get()
                    if committed_initialized and committed.is_set()
                    else {**read_live_values(), **restored_overrides}
                )
        if captured is not None:
            captured_by_id = {
                field.resolved_id: reactive.Value(
                    captured[field.input_id], read_only=True
                )
                for field in registered
                if field.input_id in captured
            }
            original = state.input
            # Inputs.__getattr__ resolves arbitrary names as reactive inputs.
            # copy.copy probes __getstate__ on Python 3.10, mutating the live
            # input map and invoking an unset reactive value. Construct instead.
            frozen = type(input)(
                {ResolvedId(key): value for key, value in captured_by_id.items()}
            )
            frozen._serializers = input._serializers

            class CommittedInputs:
                def __dir__(self) -> list[str]:
                    return sorted(set(dir(original)) | captured_by_id.keys())

                def __getitem__(self, name: str) -> Any:
                    if name in captured_by_id:
                        return captured_by_id[name]
                    return original[name]

                def __contains__(self, name: str) -> bool:
                    return self[name].is_set()

                def __getattr__(self, name: str) -> Any:
                    if name in captured_by_id:
                        return captured_by_id[name]
                    return getattr(original, name)

                async def _serialize(
                    self, *, exclude: list[str], state_dir: Any
                ) -> dict[str, Any]:
                    values = await original._serialize(
                        exclude=list(set(exclude) | resolved_ids), state_dir=state_dir
                    )
                    # Reuse Shiny's custom serializers over the frozen values.
                    # Failures stay in the ordinary URL-request error path and
                    # can never abort the app's Apply effect.
                    required = request.required if request is not None else frozenset()
                    if request is not None and request.snapshot is not None:
                        omitted = conditional_ids - required
                        exclude = list(set(exclude) | omitted)
                    frozen_values = await frozen._serialize(
                        exclude=exclude, state_dir=state_dir
                    )
                    if not required <= frozen_values.keys():
                        raise ValueError(
                            "A required bookmark input could not be serialized"
                        )
                    values.update(frozen_values)
                    return values

            state.input = CommittedInputs()

    @bookmark.on_restore
    async def _inspect_restored_bookmark(state: Any) -> None:
        nonlocal restore_inspected, committed_initialized
        if commit is not None:
            committed_initialized = False
        state_input = state.input if isinstance(state.input, Mapping) else {}
        current_values = read_live_values()
        for field in registered:
            restored = _restored_value(state_input, field)
            if restored is not None:
                restored_field_ids.add(field.input_id)
                source_id, _source_label, saved = restored
                if field.input_id in driver_ids and field.restore is None:
                    restored_driver_values[field.input_id] = saved
                if field.include_when is None and field.input_id not in baseline_values:
                    preserved_restored_fields.add(field.input_id)
                if (
                    field.include_when is not None
                    or field.input_id not in current_values
                ):
                    pending_restored_inputs[field.input_id] = {source_id: saved}
                continue
        inspect_clean_values(
            {
                input_id: value
                for input_id, value in current_values.items()
                if input_id not in restored_field_ids
            }
        )
        restore_inspected = True
        adjustments, updates = _restore_adjustments(
            state_input=state_input,
            registered=registered,
            current_values={
                field.input_id: current_values[field.input_id]
                for field in unconditional_fields
                if field.input_id in current_values
            },
            legacy_fields=legacy_fields,
        )
        registration.adjustments = adjustments
        restored_overrides.update(updates)
        for field in registered:
            if field.input_id in updates:
                _apply_choice_update(session, field, updates[field.input_id])
        await publish_capabilities()

    async def _finalize_baselines_after_first_flush() -> None:
        nonlocal restore_inspected
        if restore_inspected:
            return
        # A malformed bookmark can make Shiny suppress on_restore entirely.
        # Once the first flush completes, the inputs reflect the safe app view.
        restore_inspected = True
        with reactive.isolate():
            inspect_clean_values(read_current_values())
            await publish_capabilities()

    session.on_flushed(_finalize_baselines_after_first_flush, once=True)

    @reactive.effect
    async def _publish_capabilities() -> None:
        nonlocal capability_revision, initial_capabilities_observed
        if initial_capabilities_observed:
            capability_revision += 1
        else:
            initial_capabilities_observed = True
        await publish_capabilities()

    @reactive.effect
    @reactive.event(input[DISCOVER_INPUT_ID], ignore_none=True)
    async def _republish_capabilities() -> None:
        await publish_capabilities()

    @reactive.effect
    @reactive.event(input[SYNC_ACK_INPUT_ID], ignore_none=True)
    async def _acknowledge_url_sync() -> None:
        nonlocal acknowledged_revision
        raw_ack = input[SYNC_ACK_INPUT_ID]()
        if (
            not isinstance(raw_ack, Mapping)
            or raw_ack.get("version") != PROTOCOL_VERSION
        ):
            return
        revision = raw_ack.get("syncRevision")
        if (
            isinstance(revision, int)
            and not isinstance(revision, bool)
            and 0 <= revision <= capability_revision
        ):
            acknowledged_revision = max(acknowledged_revision, revision)

    @reactive.effect
    @reactive.event(input[REQUEST_INPUT_ID], ignore_none=True)
    async def _handle_request() -> None:
        raw_request = input[REQUEST_INPUT_ID]()
        automatic = (
            isinstance(raw_request, Mapping) and raw_request.get("purpose") == "sync"
        )
        requested_revision = (
            raw_request.get("syncRevision")
            if isinstance(raw_request, Mapping)
            else None
        )
        request_id = (
            raw_request.get("requestId", "") if isinstance(raw_request, Mapping) else ""
        )
        try:
            request_id, selected = _selection_from_request(
                raw_request, resolved_ids, allow_empty=automatic
            )
        except ValueError as error:
            await session.send_custom_message(
                ERROR_MESSAGE,
                {
                    "version": PROTOCOL_VERSION,
                    "requestId": request_id,
                    "code": "invalid_selection",
                    "message": str(error),
                    **_error_fields(error),
                },
            )
            return

        if lock.locked():
            await session.send_custom_message(
                ERROR_MESSAGE,
                {
                    "version": PROTOCOL_VERSION,
                    "requestId": request_id,
                    "code": "busy",
                    "message": "Another link is still being created.",
                },
            )
            return

        try:
            async with lock:
                try:
                    request = select_request_fields(
                        selected, automatic, raw_request.get("conditionalFields")
                    )
                except ValueError as error:
                    await session.send_custom_message(
                        ERROR_MESSAGE,
                        {
                            "version": PROTOCOL_VERSION,
                            "requestId": request_id,
                            "code": "invalid_selection",
                            "message": str(error),
                            **_error_fields(error),
                            **({"purpose": "sync"} if automatic else {}),
                        },
                    )
                    return
                if request.snapshot is not None:
                    for name in conditional_snapshot_ids & request.snapshot.keys():
                        if by_id[name].resolved_id in request.selected:
                            request.snapshot[name] = copy.deepcopy(
                                request.snapshot[name]
                            )
                token = bookmark_request.set(request)
                try:
                    create = _create_url(
                        bookmark=bookmark,
                        max_url_length=max_url_length,
                    )
                    url = await asyncio.wait_for(
                        create,
                        (
                            AUTO_SYNC_TIMEOUT_SECONDS
                            if automatic
                            else MANUAL_REQUEST_TIMEOUT_SECONDS
                        ),
                    )
                finally:
                    bookmark_request.reset(token)
            result = {"version": PROTOCOL_VERSION, "requestId": request_id, "url": url}
            if automatic:
                result["purpose"] = "sync"
            if automatic and isinstance(requested_revision, int):
                result["syncRevision"] = requested_revision
            await session.send_custom_message(
                RESULT_MESSAGE,
                result,
            )
        except asyncio.TimeoutError:
            await session.send_custom_message(
                ERROR_MESSAGE,
                {
                    "version": PROTOCOL_VERSION,
                    "requestId": request_id,
                    "code": "sync_timeout" if automatic else "request_timeout",
                    "message": (
                        "The current view took too long to save in the URL."
                        if automatic
                        else "The app took too long to create this link. Try again."
                    ),
                    **({"purpose": "sync"} if automatic else {}),
                    **(
                        {"syncRevision": requested_revision}
                        if automatic and isinstance(requested_revision, int)
                        else {}
                    ),
                },
            )
        except OverflowError:
            await session.send_custom_message(
                ERROR_MESSAGE,
                {
                    "version": PROTOCOL_VERSION,
                    "requestId": request_id,
                    "code": "url_too_long",
                    "message": "This view contains too much state for a reliable URL. Exclude a few fields and try again.",
                    **({"purpose": "sync"} if automatic else {}),
                },
            )
        except Exception:
            logger.exception("ShinyHub bookmark URL serialization failed")
            await session.send_custom_message(
                ERROR_MESSAGE,
                {
                    "version": PROTOCOL_VERSION,
                    "requestId": request_id,
                    "code": "serialization_failed",
                    "message": "Shiny could not create this link. Try again.",
                    **({"purpose": "sync"} if automatic else {}),
                },
            )

    return registration
