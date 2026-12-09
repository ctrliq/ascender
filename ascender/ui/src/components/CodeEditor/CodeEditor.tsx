import React, {
  useEffect,
  useRef,
  useCallback,
  useMemo,
  useState,
  useLayoutEffect,
} from 'react';

import { EditorState, Compartment } from '@codemirror/state';
import type { Extension } from '@codemirror/state';
import {
  EditorView,
  keymap,
  lineNumbers,
  highlightActiveLine,
  highlightActiveLineGutter,
  drawSelection,
  highlightSpecialChars,
} from '@codemirror/view';
import { defaultKeymap, history, historyKeymap } from '@codemirror/commands';
import {
  search,
  searchKeymap,
  highlightSelectionMatches,
} from '@codemirror/search';
import {
  StreamLanguage,
  syntaxHighlighting,
  indentOnInput,
  bracketMatching,
} from '@codemirror/language';
import { json } from '@codemirror/lang-json';
import { yaml } from '@codemirror/lang-yaml';
import { jinja2 } from '@codemirror/legacy-modes/mode/jinja2';
import { css } from '@codemirror/legacy-modes/mode/css';

import { useLingui } from '@lingui/react/macro';

import debounce from 'util/debounce';
import { editorTheme, editorHighlightStyle } from './theme';
import './CodeEditor.css';

const LINE_HEIGHT = 24;
// the scroll margins below: 4px above the first line and 4px below the last
const PADDING = 8;
// The ceiling on the auto height. An uncapped editor renders a line of DOM per
// line of content, and a host's facts run to thousands, which costs seconds to
// paint and lags every scroll after. Fifty rows is about what the 90vh this
// replaced allowed, and it holds the render cost flat however long the value
// is. The rest scrolls.
const MAX_ROWS = 50;
// a double click within this of the bottom-right corner resets the height
const HANDLE_SIZE = 16;

// storage can throw (private windows, blocked site data); then it is not kept
const heightKey = (id: string) => `codeEditorHeight:${id}`;
const savedHeight = (id?: string) => {
  try {
    return id ? localStorage.getItem(heightKey(id)) : null;
  } catch {
    return null;
  }
};
const saveHeight = (id: string | undefined, height: string | null) => {
  try {
    if (!id) return;
    if (height) localStorage.setItem(heightKey(id), height);
    else localStorage.removeItem(heightKey(id));
  } catch {
    // not kept
  }
};

/**
 * The languages the editor knows, named as the UI names them rather than as
 * the editor does: javascript is the JSON half of the variables toggle, and
 * is highlighted as JSON, which is what ace did with it too. css is for the
 * stylesheet an administrator uploads as a custom theme.
 */
export type CodeEditorMode = 'javascript' | 'yaml' | 'jinja2' | 'json' | 'css';

/**
 * Editing, and the cues that only mean something while editing: a read-only
 * editor shows no active line and no active gutter line, which is how the
 * detail views looked before.
 */
const editableExtensions = (readOnly: boolean): Extension =>
  readOnly
    ? [EditorView.editable.of(false), EditorState.readOnly.of(true)]
    : [
        EditorView.editable.of(true),
        EditorState.readOnly.of(false),
        highlightActiveLine(),
        highlightActiveLineGutter(),
      ];

const languages: Record<CodeEditorMode, () => Extension> = {
  javascript: json,
  json,
  yaml,
  jinja2: () => StreamLanguage.define(jinja2),
  css: () => StreamLanguage.define(css),
};

/**
 * Where the cursor sits when the editor is first entered.
 *
 * A YAML document opens with a `---` marker, so starting at the top of the
 * document puts the first keystroke on syntax rather than on the content the
 * user came for. Start below the marker instead, or at the end of it where it
 * is all there is, which is what ansible/awx#8827 asked of the editor this one
 * replaces.
 */
const openingAnchor = (doc: string, mode: CodeEditorMode): number => {
  if (mode !== 'yaml') {
    return 0;
  }
  const breakAt = doc.indexOf('\n');
  const first = breakAt === -1 ? doc : doc.slice(0, breakAt);
  if (first.trim() !== '---') {
    return 0;
  }
  return breakAt === -1 ? doc.length : breakAt + 1;
};

export interface CodeEditorProps {
  id?: string;
  value?: string;
  onChange?: (value: string) => void;
  onFocus?: () => void;
  /**
   * Declared method style on purpose: the handler is formik's own, which takes
   * an event or a field name, and it is handed straight to whichever
   * PatternFly input the field renders, which names its own event type.
   */
  onBlur?(event?: React.SyntheticEvent): void;
  mode: CodeEditorMode;
  readOnly?: boolean;
  hasErrors?: boolean;
  /** A fixed number of rows, or 'auto' to grow with the content. */
  rows?: number | 'auto';
  minRows?: number;
  maxRows?: number;
  /** A drag handle on the height; on by default unless read only. */
  resizable?: boolean;
  /** Where a dragged height is remembered; defaults to the id. */
  heightKey?: string;
  className?: string;
}

function CodeEditor({
  id,
  value = '',
  onChange = () => {},
  onFocus,
  onBlur,
  mode,
  readOnly = false,
  hasErrors = false,
  rows = 6,
  minRows = 1,
  maxRows = MAX_ROWS,
  resizable = !readOnly,
  heightKey = id,
  className = '',
}: CodeEditorProps) {
  const { t } = useLingui();
  if (rows && typeof rows !== 'number' && rows !== 'auto') {
    // eslint-disable-next-line no-console
    console.warn(
      `CodeEditor: Unexpected value for 'rows': ${rows}; expected number or 'auto'`
    );
  }

  const wrapper = useRef<HTMLDivElement>(null);
  const host = useRef<HTMLDivElement>(null);
  const view = useRef<EditorView | null>(null);

  // The handlers live in refs so that a parent re-rendering with new closures
  // does not tear the editor down and build it again, which would lose the
  // cursor on every keystroke.
  const handlers = useRef({ onChange, onFocus, onBlur });
  handlers.current = { onChange, onFocus, onBlur };

  // one debounce for the life of the editor, as ace's onChange had
  const emit = useMemo(
    () =>
      debounce((next: string) => {
        handlers.current.onChange(next);
      }, 250),
    []
  );

  // Compartments let mode, read-only and height be reconfigured in place
  // rather than by rebuilding the state.
  const language = useRef(new Compartment());
  const editable = useRef(new Compartment());
  const height = useRef(new Compartment());

  // 'auto' sizes the box from the content, one line per row, never below
  // minRows and never above maxRows, so a short value still reads as an editor
  // and a long one shows all of itself. A number of rows is a fixed height.
  // A dragged height overrides all of that.
  const [resized, setResized] = useState(false);
  const isAuto = rows === 'auto';
  const heightTheme = useMemo(() => {
    if (resized) {
      return EditorView.theme({
        '&': { height: '100%', minHeight: 0 },
        '.cm-scroller': { height: '100%', overflow: 'auto' },
      });
    }
    if (!isAuto) {
      return EditorView.theme({
        '.cm-scroller': {
          height: `${(rows as number) * LINE_HEIGHT + PADDING}px`,
          overflow: 'auto',
        },
      });
    }
    return EditorView.theme({
      '.cm-scroller': {
        minHeight: `${minRows * LINE_HEIGHT + PADDING}px`,
        maxHeight: `${maxRows * LINE_HEIGHT + PADDING}px`,
        overflow: 'auto',
      },
    });
  }, [resized, isAuto, rows, minRows, maxRows]);

  // Only a drag, or one remembered for this key, sets an inline height on the
  // host.
  // before paint, so a remembered height does not flash the default first
  useLayoutEffect(() => {
    const parent = host.current;
    if (!parent) {
      return undefined;
    }
    const saved = resizable ? savedHeight(heightKey) : null;
    parent.style.height = saved ?? '';
    setResized(!!saved);
    if (!resizable || typeof ResizeObserver === 'undefined') {
      return undefined;
    }
    const observer = new ResizeObserver(() => {
      if (parent.style.height) {
        setResized(true);
        saveHeight(heightKey, parent.style.height);
      }
    });
    observer.observe(parent);
    return () => observer.disconnect();
  }, [resizable, heightKey]);

  const resetHeight = useCallback(
    (event: React.MouseEvent<HTMLDivElement>) => {
      const parent = host.current;
      if (!parent || !resized) {
        return;
      }
      const box = parent.getBoundingClientRect();
      if (
        box.right - event.clientX > HANDLE_SIZE ||
        box.bottom - event.clientY > HANDLE_SIZE
      ) {
        return;
      }
      parent.style.height = '';
      saveHeight(heightKey, null);
      setResized(false);
    },
    [resized, heightKey]
  );

  useEffect(() => {
    const parent = host.current;
    if (!parent) {
      return undefined;
    }

    const state = EditorState.create({
      doc: value,
      selection: { anchor: openingAnchor(value, mode) },
      extensions: [
        lineNumbers(),
        highlightSpecialChars(),
        history(),
        drawSelection(),
        indentOnInput(),
        bracketMatching(),
        highlightSelectionMatches(),
        search({ top: true }),
        keymap.of([...defaultKeymap, ...historyKeymap, ...searchKeymap]),
        editorTheme,
        syntaxHighlighting(editorHighlightStyle),
        language.current.of(languages[mode]?.() ?? []),
        editable.current.of(editableExtensions(readOnly)),
        height.current.of(heightTheme),
        EditorView.updateListener.of((update) => {
          if (update.docChanged) {
            emit(update.state.doc.toString());
          }
        }),
        EditorView.domEventHandlers({
          focus: () => {
            handlers.current.onFocus?.();
          },
          blur: () => {
            handlers.current.onBlur?.();
          },
        }),
      ],
    });

    view.current = new EditorView({ state, parent });

    return () => {
      view.current?.destroy();
      view.current = null;
    };
    // built once: every prop that can change is reconfigured below
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // The editable element is the one a form label points at, and the one a
  // screen reader announces, so it carries the id and a name. Where the field
  // rendered a PatternFly label, that label is the name; otherwise a generic
  // one, because an unnamed text box is worse than a plainly named one.
  useEffect(() => {
    const content = view.current?.contentDOM;
    if (!content) {
      return;
    }
    // Editing is entered from the wrapper with Enter, so the editable content
    // stays out of the tab order. A read-only editor has no wrapper to focus
    // and still scrolls, so it is the tab stop instead: without one, a keyboard
    // user cannot reach the scroll area at all.
    content.tabIndex = readOnly ? 0 : -1;
    if (id) {
      content.id = id;
      const label = document.querySelector<HTMLElement>(
        `label[for="${CSS.escape(id)}"]`
      );
      if (label) {
        if (!label.id) {
          label.id = `${id}-label`;
        }
        content.setAttribute('aria-labelledby', label.id);
        return;
      }
    }
    content.setAttribute('aria-label', t`Code editor`);
  }, [readOnly, id, t]);

  useEffect(() => {
    view.current?.dispatch({
      effects: language.current.reconfigure(languages[mode]?.() ?? []),
    });
  }, [mode]);

  useEffect(() => {
    view.current?.dispatch({
      effects: editable.current.reconfigure(editableExtensions(readOnly)),
    });
  }, [readOnly]);

  useEffect(() => {
    view.current?.dispatch({
      effects: height.current.reconfigure(heightTheme),
    });
  }, [heightTheme]);

  // A value arriving from outside replaces the document, with the cursor kept
  // where it was as far as the new length allows. Typing does not come back
  // through here: onChange is debounced, so the value the parent hands back is
  // the text the document already holds and this is a no-op.
  useEffect(() => {
    const editor = view.current;
    if (!editor) {
      return;
    }
    const current = editor.state.doc.toString();
    if (value === current) {
      return;
    }
    const anchor = Math.min(editor.state.selection.main.anchor, value.length);
    editor.dispatch({
      changes: { from: 0, to: current.length, insert: value },
      selection: { anchor },
    });
  }, [value]);

  const listen = useCallback((event: KeyboardEvent) => {
    if (wrapper.current === document.activeElement && event.key === 'Enter') {
      event.preventDefault();
      event.stopPropagation();
      view.current?.focus();
    }
  }, []);

  useEffect(() => {
    const wrapperEl = wrapper.current;
    if (!wrapperEl) {
      return undefined;
    }
    wrapperEl.addEventListener('keydown', listen);

    return () => {
      wrapperEl.removeEventListener('keydown', listen);
    };
  }, [listen]);

  // Escape and Shift-Tab hand focus back to the wrapper, which is what the
  // helper text below the editor promises.
  const escape = useCallback((event: React.KeyboardEvent) => {
    // Escape closes the search panel first, where one is open: the editor's own
    // keymap handles that and marks the event, so this leaves it alone.
    if (event.defaultPrevented) {
      return;
    }
    if (event.key === 'Escape' || (event.key === 'Tab' && event.shiftKey)) {
      event.preventDefault();
      event.stopPropagation();
      wrapper.current?.focus();
    }
  }, []);

  return (
    <>
      <div
        className="ascender-code-editor__focus-wrapper"
        ref={wrapper}
        tabIndex={readOnly ? -1 : 0}
      >
        {/* The host div is where CodeMirror mounts; the textbox role and the
            keyboard handling belong to the editor it creates inside. */}
        {/* eslint-disable-next-line jsx-a11y/no-static-element-interactions */}
        <div
          ref={host}
          data-cy="code-editor"
          className={[
            'ascender-code-editor__wrapper',
            hasErrors && 'ascender-code-editor__wrapper--has-errors',
            readOnly && 'ascender-code-editor__wrapper--read-only',
            resizable && 'ascender-code-editor__wrapper--resizable',
            resized && 'ascender-code-editor__wrapper--resized',
            'pf-v6-c-form-control',
            resizable && 'pf-m-resize-vertical',
            className,
          ]
            .filter(Boolean)
            .join(' ')}
          onKeyDown={escape}
          onDoubleClick={resetHeight}
        />
      </div>
      {!readOnly && (
        <div
          className="pf-v6-c-form__helper-text keyboard-help-text"
          aria-live="polite"
        >
          {t`Press Enter to edit. Press ESC to stop editing.`}
        </div>
      )}
    </>
  );
}
export default CodeEditor;
