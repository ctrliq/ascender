/* The host and group picker of the Limit fields (job template and workflow
   template forms, and the launch, schedule and node prompts). The button at
   the end of a [data-limit-field] input group opens a modal listing the
   chosen inventory's groups and hosts. Each row includes a name in the
   pattern, intersects with it (&) or excludes it (!). The pattern's text is
   the only state: rows show what it says, and it can be typed in too. */
(function () {
  'use strict';
  var A = window.ASCENDER || {}, U = A.ui;
  if (!U) return;
  var $ = U.$, $$ = U.$$, el = U.el, esc = U.esc, api = U.api, ICON = U.ICON;
  var PAGE_SIZE = 10;
  var OPS = [['', t('Include')], ['&', t('Intersect (&)')], ['!', t('Exclude (!)')]];

  // ------------------------------------------------------------ patterns
  // isAddress is Ansible's parse_address with allow_ranges: whether the text
  // is one IPv4 or IPv6 address or host name, [x:y] ranges and a port
  // included, and so a single pattern although it holds colons.
  var IPV4 = (function () {
    var part = '(?:[01]?[0-9]{1,2}|2[0-4][0-9]|25[0-5]|\\[[0-9]+:[0-9]+(?::[0-9]+)?\\])';
    return new RegExp('^(?:' + part + '\\.){3}' + part + '$');
  })();
  var IPV6 = (function () {
    var h = '(?:[0-9a-f]{1,4}|\\[[0-9a-f]+:[0-9a-f]+(?::[0-9]+)?\\])', v4 = '(?:' + h + '\\.){3}' + h;
    var forms = ['(?:' + h + ':){7}' + h, '(?:' + h + ':){1,6}:', ':(?::' + h + '){1,6}', h + '?::',
      '(?:0:){6}' + v4, '::(?:ffff:)?' + v4, '(?:0:){5}ffff:' + v4];
    // a::b, with at most seven parts in all
    for (var n = 1; n <= 6; n++) forms.push('(?:' + h + ':){' + n + '}(?::' + h + '){1,' + (7 - n) + '}');
    return new RegExp('^(?:' + forms.join('|') + ')$', 'i');
  })();
  var HOSTNAME = (function () {
    var range = '\\[(?:[a-z]:[a-z]|[0-9]+:[0-9]+)(?::[0-9]+)?\\]', word = '\\p{L}\\p{N}_';
    var label = '(?:[' + word + ']|' + range + ')(?:[' + word + '\\-]|' + range + ')*';
    return new RegExp('^' + label + '(?:\\.' + label + ')*$', 'iu');
  })();
  function isAddress(text) {
    // The port: [host]:22, then host:22.
    var host = text.replace(/^\[(.+)\]:[0-9]+$/, '$1').replace(/^((?:[^:[\]]|\[[^\]]*\])*):[0-9]+$/, '$1');
    // No label of a host name ends with a dash or an underscore.
    return IPV4.test(host) || IPV6.test(host) || (HOSTNAME.test(host) && !/[_-](?:\.|$)/.test(host));
  }
  // split is Ansible's split_host_pattern: commas separate patterns; without
  // one, colons and spaces do, outside brackets (web[0:5]).
  function split(text) {
    var parts;
    if (text.indexOf(',') >= 0) parts = text.split(',');
    else if (isAddress(text.trim())) parts = [text];
    else parts = text.match(/(?:[^\s:[\]]|\[[^\]]*\])+/g) || [];
    return parts.map(function (p) { return p.trim(); }).filter(Boolean);
  }
  // join writes patterns with commas, which unlike colons are safe beside
  // IPv6 addresses. A lone pattern that would be split (a name with a space)
  // keeps a trailing comma, which Ansible ignores.
  function join(parts) {
    var text = parts.join(',');
    return parts.length === 1 && split(text)[0] !== text ? text + ',' : text;
  }
  // opOf is how the pattern uses a name: '', '&', '!', or null if it doesn't.
  // Of several uses the last in OPS counts, whatever their order: Ansible
  // applies the plain patterns first, then every &, then every !.
  function opOf(text, name) {
    var parts = split(text), op = null;
    OPS.forEach(function (o) { if (parts.indexOf(o[0] + name) >= 0) op = o[0]; });
    return op;
  }
  // setOp writes a name into the pattern with an operator, in the place it
  // had, or takes it out (op null). The other patterns are kept as typed.
  function setOp(text, name, op) {
    var out = [], placed = op === null;
    split(text).forEach(function (p) {
      if (!OPS.some(function (o) { return p === o[0] + name; })) out.push(p);
      else if (!placed) { out.push(op + name); placed = true; }
    });
    if (!placed) out.push(op + name);
    return join(out);
  }
  // writable says whether a pattern can target exactly this name. One with a
  // comma, or that starts with an operator, has none. One with wildcard or
  // subscript characters (web*, web[0]) would match other names as well,
  // except a host's without an operator, which Ansible looks up by name first.
  function writable(name, op, isHost) {
    if (/^[!&~@]|,/.test(name) || name !== name.trim()) return false;
    return !/[*?[]/.test(name) || (isHost && op === '');
  }

  // ------------------------------------------------------------ field
  // The inventory is the one the field names (a prompt's), else its form's.
  function inventoryOf(field) {
    if (field.hasAttribute('data-inventory')) return { id: field.getAttribute('data-inventory'), name: field.getAttribute('data-inventory-name') || '' };
    var form = field.closest('form'), id = form && $('[name=inventory]', form), name = form && $('[name=inventory_name]', form);
    return { id: id ? id.value : '', name: name ? name.value : '' };
  }
  function sync(field) {
    var none = !inventoryOf(field).id, button = $('[data-limit-pick]', field);
    button.disabled = none;
    // On the wrapper: a disabled button gets no pointer events.
    if (none) U.setTooltip(button.parentNode, t('An inventory is needed to choose hosts and groups'));
    else U.clearTooltip(button.parentNode);
  }
  // limitField wraps a prompt's Limit input with the button.
  A.limitField = function (control, inventory) {
    var id = inventory && inventory.id;
    return '<div class="pf-v6-c-input-group" data-limit-field data-inventory="' + esc(id || '') + '" data-inventory-name="' + esc((inventory && inventory.name) || '') + '"><div class="pf-v6-c-input-group__item pf-m-fill">' + control + '</div>' +
      '<div class="pf-v6-c-input-group__item"' + (id ? '' : ' data-tooltip="' + esc(t('An inventory is needed to choose hosts and groups')) + '"') + '><button class="pf-v6-c-button pf-m-control" type="button" aria-label="' + esc(t('Select hosts and groups')) + '" data-limit-pick' + (id ? '' : ' disabled') + '><span class="pf-v6-c-button__icon">' + ICON.search + '</span></button></div></div>';
  };
  $$('[data-limit-field]').forEach(function (field) {
    sync(field);
    var form = field.closest('form');
    if (form) form.addEventListener('change', function (e) { if (e.target.name === 'inventory') sync(field); });
  });
  document.addEventListener('click', function (e) {
    var button = e.target.closest && e.target.closest('[data-limit-pick]');
    if (button) open(button);
  });

  // ------------------------------------------------------------ modal
  function open(button) {
    var field = button.closest('[data-limit-field]'), input = $('input', field), inventory = inventoryOf(field);
    if (!inventory.id) return;
    var tabs = [{ key: 'groups', name: t('Groups') }, { key: 'hosts', name: t('Hosts') }];
    var tab = 'groups', page = 1, search = '', count = 0, seq = 0, pending = false;
    var m = el('<div class="pf-v6-c-backdrop" data-modal data-limit-modal><div class="pf-v6-l-bullseye"><div class="pf-v6-c-modal-box pf-m-lg" role="dialog" aria-modal="true" aria-labelledby="limit-picker-title">' +
      '<div class="pf-v6-c-modal-box__close"><button class="pf-v6-c-button pf-m-plain" type="button" aria-label="' + esc(t('Close')) + '" data-limit-cancel><span class="pf-v6-c-button__icon">' + ICON.close + '</span></button></div>' +
      '<header class="pf-v6-c-modal-box__header"><h1 class="pf-v6-c-modal-box__title" id="limit-picker-title"><span class="pf-v6-c-modal-box__title-text">' + esc(t('Select hosts and groups')) + '</span></h1>' +
      '<div class="pf-v6-c-modal-box__description">' + esc(t('Inventory')) + ': <b>' + esc(inventory.name) + '</b></div></header>' +
      '<div class="pf-v6-c-modal-box__body">' +
      '<div class="pf-v6-c-form__group"><div class="pf-v6-c-form__group-label"><label class="pf-v6-c-form__label" for="limit-picker-pattern"><span class="pf-v6-c-form__label-text">' + esc(t('Limit')) + '</span></label></div>' +
      '<div class="pf-v6-c-form__group-control"><span class="pf-v6-c-form-control"><input id="limit-picker-pattern" type="text" autocomplete="off" spellcheck="false" aria-describedby="limit-picker-help" data-limit-pattern></span>' +
      '<div class="pf-v6-c-form__helper-text" id="limit-picker-help"><div class="pf-v6-c-helper-text"><div class="pf-v6-c-helper-text__item"><span class="pf-v6-c-helper-text__item-text">' +
      esc(t('Include adds hosts, Intersect (&) keeps only the hosts that are also in the chosen name, and Exclude (!) removes them. You can also type patterns here, separated by commas: wildcards (web*), positions in a group (web[0:5]) or regular expressions (~web|db).')) +
      ' <a href="https://docs.ansible.com/ansible/latest/inventory_guide/intro_patterns.html" target="_blank" rel="noopener noreferrer">' + esc(t('Ansible documentation')) + '</a></span></div></div></div></div></div>' +
      '<div class="pf-v6-c-tabs ascender-limit-picker__tabs"><ul class="pf-v6-c-tabs__list" role="tablist">' + tabs.map(function (x) { return '<li class="pf-v6-c-tabs__item" role="presentation"><button class="pf-v6-c-tabs__link" type="button" role="tab" id="limit-picker-tab-' + x.key + '" aria-controls="limit-picker-panel" data-limit-tab="' + x.key + '"><span class="pf-v6-c-tabs__item-text">' + esc(x.name) + '</span></button></li>'; }).join('') + '</ul></div>' +
      '<div role="tabpanel" id="limit-picker-panel"><div class="pf-v6-c-toolbar"><div class="pf-v6-c-toolbar__content"><div class="pf-v6-c-toolbar__content-section"><div class="pf-v6-c-toolbar__group pf-m-filter-group"><div class="pf-v6-c-toolbar__item"><div class="pf-v6-c-input-group"><div class="pf-v6-c-input-group__item pf-m-fill"><span class="pf-v6-c-form-control"><input type="search" aria-label="' + esc(t('Search text input')) + '" placeholder="' + esc(t('Search by name')) + '" data-limit-search></span></div><div class="pf-v6-c-input-group__item"><button class="pf-v6-c-button pf-m-control" type="button" aria-label="' + esc(t('Search submit button')) + '" data-limit-go><span class="pf-v6-c-button__icon">' + ICON.search + '</span></button></div></div></div></div>' +
      '<div class="pf-v6-c-toolbar__item pf-m-pagination"><div class="pf-v6-c-pagination pf-m-compact"><div class="pf-v6-c-pagination__total-items" data-limit-count></div><nav class="pf-v6-c-pagination__nav" aria-label="' + esc(t('Pagination')) + '"><div class="pf-v6-c-pagination__nav-control"><button class="pf-v6-c-button pf-m-plain" type="button" aria-label="' + esc(t('Go to previous page')) + '" data-limit-prev disabled>&#8249;</button></div><div class="pf-v6-c-pagination__nav-control"><button class="pf-v6-c-button pf-m-plain" type="button" aria-label="' + esc(t('Go to next page')) + '" data-limit-next disabled>&#8250;</button></div></nav></div></div></div></div></div>' +
      '<table class="pf-v6-c-table pf-m-compact ascender-lookup-table" role="grid" aria-labelledby="limit-picker-title"><tbody class="pf-v6-c-table__tbody" data-limit-rows></tbody></table></div></div>' +
      '<footer class="pf-v6-c-modal-box__footer"><button class="pf-v6-c-button pf-m-primary" type="button" data-limit-save><span class="pf-v6-c-button__text">' + esc(t('Select')) + '</span></button><button class="pf-v6-c-button pf-m-link" type="button" data-limit-cancel><span class="pf-v6-c-button__text">' + esc(t('Cancel')) + '</span></button></footer></div></div></div>');
    var pattern = $('[data-limit-pattern]', m), rows = $('[data-limit-rows]', m), tabBar = $('.ascender-limit-picker__tabs', m);
    pattern.value = input.value;

    function close() {
      document.removeEventListener('keydown', onKey, true);
      U.closeModal(m); m.remove();
      if (button.isConnected) button.focus();
    }
    // Escape closes this modal only, not the prompt it was opened over.
    function onKey(e) {
      if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); close(); }
      else if (e.key === 'Tab') trapTab(e);
    }
    // trapTab keeps Tab and Shift+Tab going round this modal. Focus held by
    // something else, such as the session timeout's modal, is left alone.
    function trapTab(e) {
      var at = document.activeElement, inside = m.contains(at);
      if (!inside && at && at !== document.body) return;
      var stops = $$('button:not([disabled]), a[href], input:not([disabled])', m), first = stops[0], last = stops[stops.length - 1];
      if (inside && at !== (e.shiftKey ? first : last)) return;
      e.preventDefault(); (e.shiftKey ? last : first).focus();
    }
    document.addEventListener('keydown', onKey, true);

    // mark shows on each row how the pattern uses its name.
    function mark() {
      $$('[data-limit-op]', rows).forEach(function (b) {
        var on = opOf(pattern.value, b.getAttribute('data-limit-name')) === b.getAttribute('data-limit-op');
        b.classList.toggle('pf-m-selected', on); b.setAttribute('aria-pressed', on ? 'true' : 'false');
      });
    }
    function message(text) { rows.innerHTML = '<tr class="pf-v6-c-table__tr"><td class="pf-v6-c-table__td">' + esc(text) + '</td></tr>'; }
    function load() {
      var mine = ++seq;
      pending = true;
      api('GET', '/api/v2/inventories/' + encodeURIComponent(inventory.id) + '/' + tab + '/?order_by=name&page_size=' + PAGE_SIZE + '&page=' + page + (search ? '&name__icontains=' + encodeURIComponent(search) : '')).then(function (r) {
        if (mine !== seq) return;
        pending = false;
        count = r.ok ? r.data.count : 0;
        if (!r.ok) message(U.errorText(r));
        else if (!count) message(t('No results found'));
        else rows.innerHTML = r.data.results.map(function (item) {
          return '<tr class="pf-v6-c-table__tr"><td class="pf-v6-c-table__td" data-label="' + esc(t('Name')) + '"><b>' + esc(item.name) + '</b></td><td class="pf-v6-c-table__td pf-v6-c-table__action"><div class="pf-v6-c-toggle-group pf-m-compact" role="group" aria-label="' + esc(item.name) + '">' +
            OPS.map(function (o) { return '<div class="pf-v6-c-toggle-group__item"><button type="button" class="pf-v6-c-toggle-group__button" data-limit-op="' + esc(o[0]) + '" data-limit-name="' + esc(item.name) + '"' + (writable(item.name, o[0], tab === 'hosts') ? '' : ' disabled') + '><span class="pf-v6-c-toggle-group__text">' + esc(o[1]) + '</span></button></div>'; }).join('') + '</div></td></tr>';
        }).join('');
        $('[data-limit-count]', m).innerHTML = '<b>' + (count ? (page - 1) * PAGE_SIZE + 1 : 0) + ' - ' + Math.min(page * PAGE_SIZE, count) + '</b> ' + esc(t('of')) + ' <b>' + count + '</b>';
        $('[data-limit-prev]', m).disabled = page <= 1; $('[data-limit-next]', m).disabled = page * PAGE_SIZE >= count;
        mark();
      }, function () { if (mine === seq) { pending = false; message(t('Something went wrong...')); } });
    }
    // turn changes the page. It waits for the one being loaded, whose count
    // says which pages there are; the buttons aren't disabled meanwhile, as
    // that would drop the keyboard's focus.
    function turn(by) { if (!pending) { page += by; load(); } }
    function showTab(key) {
      tab = key; page = 1;
      $$('[data-limit-tab]', m).forEach(function (b) {
        var on = b.getAttribute('data-limit-tab') === key;
        b.parentNode.classList.toggle('pf-m-current', on); b.setAttribute('aria-selected', on ? 'true' : 'false');
        if (on) {
          tabBar.style.setProperty('--pf-v6-c-tabs--link-accent--length', b.parentNode.offsetWidth + 'px');
          tabBar.style.setProperty('--pf-v6-c-tabs--link-accent--start', b.parentNode.offsetLeft + 'px');
          $('#limit-picker-panel', m).setAttribute('aria-labelledby', b.id);
        }
      });
      load();
    }
    function find() { search = $('[data-limit-search]', m).value.trim(); page = 1; load(); }
    function save() {
      input.value = pattern.value.trim();
      input.dispatchEvent(new Event('input', { bubbles: true })); input.dispatchEvent(new Event('change', { bubbles: true }));
      close();
    }

    rows.addEventListener('click', function (e) {
      var b = e.target.closest('[data-limit-op]');
      if (!b) return;
      var name = b.getAttribute('data-limit-name'), op = b.getAttribute('data-limit-op');
      pattern.value = setOp(pattern.value, name, opOf(pattern.value, name) === op ? null : op);
      mark();
    });
    pattern.addEventListener('input', mark);
    pattern.addEventListener('keydown', function (e) { if (e.key === 'Enter') { e.preventDefault(); save(); } });
    $$('[data-limit-tab]', m).forEach(function (b) { b.addEventListener('click', function () { showTab(b.getAttribute('data-limit-tab')); }); });
    $('[data-limit-go]', m).addEventListener('click', find);
    $('[data-limit-search]', m).addEventListener('keydown', function (e) { if (e.key === 'Enter') { e.preventDefault(); find(); } });
    $('[data-limit-prev]', m).addEventListener('click', function () { turn(-1); });
    $('[data-limit-next]', m).addEventListener('click', function () { turn(1); });
    $('[data-limit-save]', m).addEventListener('click', save);
    $$('[data-limit-cancel]', m).forEach(function (b) { b.addEventListener('click', close); });

    // Beside the other modals' root, which may hold the prompt.
    document.body.appendChild(m); U.openModal(m);
    showTab(tab);
  }
})();
