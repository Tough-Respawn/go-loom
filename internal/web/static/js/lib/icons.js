// Icônes SVG monochromes locales (UI-21), construites par Preact : aucune chaîne HTML.
import { html } from '../../vendor/preact-htm.js';

const P = (d) => html`<path d=${d} />`;
const C = (cx, cy, r) => html`<circle cx=${cx} cy=${cy} r=${r} />`;
const R = (x, y, w, h) => html`<rect x=${x} y=${y} width=${w} height=${h} rx="2" />`;

const SHAPES = {
  think: [P('M9 18h6'), P('M10 21h4'), P('M8 13a5 5 0 1 1 8 0c-1 1-1.5 2-1.5 3h-5c0-1-.5-2-1.5-3z')],
  terminal: [R(3, 4, 18, 16), P('M7 9l3 3-3 3'), P('M12 15h5')],
  file: [P('M7 3h7l5 5v13H7z'), P('M14 3v5h5'), P('M10 13h6'), P('M10 17h6')],
  search: [C(11, 11, 6), P('M20 20l-4.5-4.5')],
  edit: [P('M4 20l4-1 11-11-3-3L5 16z'), P('M13 7l3 3')],
  globe: [C(12, 12, 9), P('M3 12h18'), P('M12 3a14 14 0 0 1 0 18a14 14 0 0 1 0-18')],
  agent: [C(12, 8, 3.5), P('M5 20a7 7 0 0 1 14 0')],
  agents: [C(9, 8, 3), P('M3 19a6 6 0 0 1 12 0'), C(17, 9, 2.5), P('M15.5 14.5a5 5 0 0 1 5.5 4.5')],
  note: [P('M6 3h12v18l-6-4-6 4z')],
  puzzle: [P('M10 3a2 2 0 0 1 4 0v2h4v4h2a2 2 0 0 1 0 4h-2v4h-4v2a2 2 0 0 1-4 0v-2H6v-4H4a2 2 0 0 1 0-4h2V5h4z')],
  gauge: [C(12, 12, 9), P('M12 7v5l3 2')],
  wrench: [P('M14 6a4 4 0 0 0 4 6l-8 8-3-3 8-8a4 4 0 0 1-1-3z')],
  shield: [P('M12 3l7 3v6c0 4-3 7-7 9-4-2-7-5-7-9V6z')],
  chat: [P('M4 5h16v10H9l-5 4z')],
  image: [R(3, 4, 18, 16), C(8.5, 9, 1.6), P('M21 16l-5-5-9 9')],
  alert: [P('M12 4l9 16H3z'), P('M12 10v4'), P('M12 17v.01')],
  folder: [P('M3 6h6l2 2h10v11H3z')],
  gear: [C(12, 12, 3), P('M12 2v3M12 19v3M2 12h3M19 12h3M4.9 4.9l2.1 2.1M17 17l2.1 2.1M4.9 19.1L7 17M17 7l2.1-2.1')],
  check: [P('M5 12.5l4.5 4.5L19 7')],
  x: [P('M6 6l12 12'), P('M18 6L6 18')],
  chevron: [P('M9 6l6 6-6 6')],
  expand: [P('M4 9V4h5'), P('M20 9V4h-5'), P('M4 15v5h5'), P('M20 15v5h-5')],
  clip: [R(3, 5, 18, 14), C(9, 10, 1.6), P('M21 17l-6-6-8 8')],
  menu: [P('M4 7h16'), P('M4 12h16'), P('M4 17h16')],
  eye: [P('M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12z'), C(12, 12, 3)],
  eyeOff: [P('M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12z'), C(12, 12, 3), P('M4 4l16 16')],
};

export function Icon({ name, cls }) {
  return html`<svg class=${'ico ' + (cls || '')} viewBox="0 0 24 24" fill="none" stroke="currentColor"
    stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${SHAPES[name] || SHAPES.wrench}</svg>`;
}

const BY_TOOL = {
  run_shell: 'terminal', run_python: 'terminal', read_file: 'file', read_image: 'file', list_dir: 'file', code_outline: 'file',
  code_diagnostics: 'file', find_files: 'search', search_text: 'search', tool_search: 'search',
  write_file: 'edit', append_file: 'edit', edit_file: 'edit', format_code: 'edit', web_search: 'globe',
  fetch_url: 'globe', check_page: 'globe', serve_and_check: 'globe', watch_video: 'globe',
  dispatch_agent: 'agent', submit_result: 'agent', run_workflow: 'agents', remember: 'note', recall: 'note',
  write_note: 'note', read_note: 'note', manage_todos: 'note', use_skill: 'puzzle', add_marketplace: 'puzzle',
  install_plugin: 'puzzle', list_plugins: 'puzzle', calculate: 'gauge', current_date: 'gauge', monitor: 'gauge',
};

// toolIcon : icône d'un outil d'après son nom ; un outil inconnu (MCP) prend la clé.
export const toolIcon = (name) => BY_TOOL[name] || 'wrench';

// Outils qui modifient le système, gardés par le mode de permission (UI-70).
export const DANGER = new Set(['serve_and_check', 'run_workflow', 'add_marketplace', 'install_plugin',
  'write_file', 'append_file', 'edit_file', 'format_code', 'run_shell', 'run_python', 'monitor']);
