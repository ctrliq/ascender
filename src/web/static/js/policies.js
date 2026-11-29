/* Policy enforcement's pages: the policy form's condition builder, its
   expression editor and test, the scope lookups whose resource follows the
   scope type, a policy's delete button, and the OPA connection test on the
   policy settings form. The builder's fields and operators come from
   /api/v2/policies/builder/; the server turns the tree into CEL. */
(function () {
  'use strict';
  var U = (window.ASCENDER || {}).ui;
  if (!U) return;
  var $ = U.$, $$ = U.$$, esc = U.esc, el = U.el;
  var t = window.t || function (s) { return s; };

  // ------------------------------------------------------------ scope lookups
  $$('[data-policy-scope-type]').forEach(function (sel) {
    var form = sel.closest('form');
    var wrap = $('[data-policy-scope-object]', form);
    if (!wrap) return;
    var group = $('[data-lookup]', wrap);
    sel.addEventListener('change', function () {
      var opt = sel.options[sel.selectedIndex];
      var res = opt ? opt.getAttribute('data-resource') : '';
      wrap.hidden = !res;
      if (!group) return;
      group.setAttribute('data-resource', res || '');
      var id = $('[data-lookup-id]', group), name = $('[data-lookup-name]', group), hidden = $('[data-lookup-hidden-name]', group);
      if (id) id.value = '';
      if (name) name.value = '';
      if (hidden) hidden.value = '';
    });
  });

  // ------------------------------------------------------------ policy roles
  $$('[data-policy-role-toggle]').forEach(function (btn) {
    btn.addEventListener('click', function () {
      var revoke = btn.hasAttribute('data-revoke');
      var body = { id: Number(btn.getAttribute('data-user')) };
      if (revoke) body.disassociate = true;
      function go(m) {
        U.api('POST', btn.getAttribute('data-policy-role-toggle'), body).then(function (res) {
          if (res.ok) { window.location.reload(); return; }
          if (m) U.closeModal(m);
          U.errorModal(revoke ? t('Failed to revoke role.') : t('Failed to grant role.'), U.errorText(res));
        });
      }
      if (!revoke) { go(null); return; }
      U.confirmModal({ title: t('Revoke role'), body: t('Are you sure you want to revoke:'), items: [btn.getAttribute('data-role-name')], confirmLabel: t('Revoke'), onConfirm: go });
    });
  });

  // ------------------------------------------------------------ settings form
  // The settings the chosen mode does not use are hidden, not removed, so
  // their values are kept.
  var modeSel = $('[data-policy-settings-form] [data-policy-setting="POLICY_MODE"]');
  if (modeSel) {
    var showFor = function () {
      var mode = modeSel.value;
      $$('[data-policy-settings-form] [data-policy-show]').forEach(function (g) {
        var kind = g.getAttribute('data-policy-show');
        g.hidden = kind === 'external' ? mode !== 'external' : mode === 'disabled';
      });
    };
    modeSel.addEventListener('change', showFor);
  }

  // ------------------------------------------------------------ OPA test
  var opaBtn = $('[data-policy-test-opa]');
  if (opaBtn) {
    opaBtn.addEventListener('click', function () {
      var form = opaBtn.closest('form'), out = $('[data-policy-test-opa-result]', form), body = {};
      $$('input[name^="OPA_"], select[name^="OPA_"], textarea[name^="OPA_"]', form).forEach(function (f) {
        var v = f.type === 'checkbox' ? f.checked : f.value;
        if (f.name === 'OPA_AUTH_CUSTOM_HEADERS') { try { v = v.trim() ? JSON.parse(v) : {}; } catch (e) { /* the API names the error */ } }
        if ((f.name === 'OPA_PORT' || f.name === 'OPA_REQUEST_RETRIES' || f.name === 'OPA_REQUEST_TIMEOUT') && v !== '') v = Number(v);
        body[f.name] = v;
      });
      opaBtn.classList.add('pf-m-in-progress'); opaBtn.disabled = true;
      U.api('POST', '/api/v2/policy_settings/test_opa/', body).then(function (res) {
        opaBtn.classList.remove('pf-m-in-progress'); opaBtn.disabled = false;
        var ok = res.ok && res.data && res.data.success;
        var msg = ok ? t('Connected to the OPA server.') : (res.ok && res.data ? res.data.error : U.errorText(res));
        out.innerHTML = '<div class="pf-v6-c-helper-text"><div class="pf-v6-c-helper-text__item ' + (ok ? 'pf-m-success' : 'pf-m-error') + '"><span class="pf-v6-c-helper-text__item-text">' + esc(msg) + '</span></div></div>';
      });
    });
  }

  // ------------------------------------------------------------ builder
  var form = $('[data-policy-form]');
  var host = form && $('[data-policy-builder]', form);
  if (!host) return;
  var jsonInput = $('[data-policy-builder-json]', form), editorInput = $('[data-policy-editor]', form);
  var exprPane = $('[data-policy-expression-pane]', form), exprInput = $('[data-policy-expression]', form);
  var preview = $('[data-policy-preview]', form), previewText = $('[data-policy-preview-text]', form);
  var meta = null, tree = null, lastExpr = '';
  var caretTpl = $('[data-policy-caret]', form), CARET = caretTpl ? caretTpl.innerHTML : '';
  try { tree = JSON.parse(jsonInput.value || ''); } catch (e) { tree = null; }
  if (!tree || typeof tree !== 'object') tree = { op: 'and', children: [] };
  if (!tree.op) tree = { op: 'and', children: [tree] };

  var DAYS = [t('Sunday'), t('Monday'), t('Tuesday'), t('Wednesday'), t('Thursday'), t('Friday'), t('Saturday')];

  function field(key) { for (var i = 0; i < meta.fields.length; i++) { if (meta.fields[i].key === key) return meta.fields[i]; } return null; }
  function operator(f, key) { var ops = (f && meta.operators[f.kind]) || []; for (var i = 0; i < ops.length; i++) { if (ops[i].key === key) return ops[i]; } return ops[0]; }
  function jobTypes() { return $$('[data-policy-job-type]', form).filter(function (c) { return c.checked; }).map(function (c) { return c.value; }); }
  function fieldApplies(f) { var types = jobTypes(); if (!types.length) return true; return types.some(function (x) { return f.job_types.indexOf(x) >= 0; }); }

  function select(opts, value, attrs) {
    return '<span class="pf-v6-c-form-control"><select ' + (attrs || '') + '>' + opts.map(function (o) {
      if (o.group) return '<optgroup label="' + esc(o.group) + '">' + o.items.map(function (i) { return '<option value="' + esc(i[0]) + '"' + (String(i[0]) === String(value) ? ' selected' : '') + '>' + esc(i[1]) + '</option>'; }).join('') + '</optgroup>';
      return '<option value="' + esc(o[0]) + '"' + (String(o[0]) === String(value) ? ' selected' : '') + '>' + esc(o[1]) + '</option>';
    }).join('') + '</select><span class="pf-v6-c-form-control__utilities"><span class="pf-v6-c-form-control__toggle-icon">' + CARET + '</span></span></span>';
  }
  function input(value, attrs) { return '<span class="pf-v6-c-form-control"><input type="text" value="' + esc(value == null ? '' : value) + '" ' + (attrs || '') + '></span>'; }
  function button(label, attrs, cls) { return '<button type="button" class="pf-v6-c-button ' + (cls || 'pf-m-link pf-m-inline') + '" ' + attrs + '><span class="pf-v6-c-button__text">' + esc(label) + '</span></button>'; }

  function fieldOptions(cur) {
    var groups = {}, order = [];
    meta.fields.forEach(function (f) {
      if (!fieldApplies(f) && f.key !== cur) return;
      if (!groups[f.group]) { groups[f.group] = []; order.push(f.group); }
      groups[f.group].push([f.key, t(f.label)]);
    });
    return order.map(function (g) { return { group: t(g), items: groups[g] }; });
  }

  function valueEditor(node, f, op) {
    var v = node.value;
    switch (op.value) {
      case '': return '';
      case 'list': return input(Array.isArray(v) ? v.join(', ') : (v || ''), 'data-b-value data-b-list placeholder="' + esc(t('a, b, c')) + '" aria-label="' + esc(t('Values')) + '"');
      case 'number': return '<span class="pf-v6-c-form-control"><input type="number" value="' + esc(v == null ? '' : v) + '" data-b-value data-b-number aria-label="' + esc(t('Value')) + '"></span>';
      case 'days':
        var days = Array.isArray(v) ? v : [];
        return '<span class="ascender-policy-days">' + DAYS.map(function (d, i) {
          return '<label class="pf-v6-c-check pf-m-inline"><input class="pf-v6-c-check__input" type="checkbox" data-b-day="' + i + '"' + (days.indexOf(i) >= 0 ? ' checked' : '') + '><span class="pf-v6-c-check__label">' + esc(d.slice(0, 3)) + '</span></label>';
        }).join('') + '</span>' + input(node.tz || 'UTC', 'data-b-tz aria-label="' + esc(t('Time zone')) + '" class="ascender-policy-tz"');
      case 'hours':
        var h = v && typeof v === 'object' ? v : { from: 9, to: 17 };
        var hours = []; for (var i = 0; i <= 24; i++) hours.push([i, (i < 10 ? '0' : '') + i + ':00']);
        return select(hours, h.from, 'data-b-from aria-label="' + esc(t('From')) + '"') + ' ' + esc(t('to')) + ' ' + select(hours, h.to, 'data-b-to aria-label="' + esc(t('To')) + '"') + input(node.tz || 'UTC', 'data-b-tz aria-label="' + esc(t('Time zone')) + '" class="ascender-policy-tz"');
    }
    var list = f && f.choices && f.choices.length ? ' list="policy-choices-' + esc(f.key.replace(/\W/g, '_')) + '"' : '';
    return input(v == null ? '' : v, 'data-b-value aria-label="' + esc(t('Value')) + '"' + list + (op.value === 'regex' ? ' placeholder="' + esc(t('regular expression')) + '"' : ''));
  }

  function renderCondition(node, path) {
    if (!node.field) node.field = meta.fields[0].key;
    var f = field(node.field) || meta.fields[0];
    var op = operator(f, node.operator); node.operator = op.key;
    var ops = meta.operators[f.kind].map(function (o) { return [o.key, t(o.label)]; });
    return '<div class="ascender-policy-cond" data-b-path="' + path + '">' +
      select(fieldOptions(node.field), node.field, 'data-b-field aria-label="' + esc(t('Field')) + '"') +
      (f.kind === 'variable' ? input(node.var || '', 'data-b-var placeholder="' + esc(t('variable name')) + '" aria-label="' + esc(t('Variable name')) + '"') : '') +
      select(ops, op.key, 'data-b-op aria-label="' + esc(t('Operator')) + '"') +
      valueEditor(node, f, op) +
      '<button type="button" class="pf-v6-c-button pf-m-plain" data-b-remove aria-label="' + esc(t('Remove')) + '"><span class="pf-v6-c-button__icon">' + U.ICON.close + '</span></button>' +
      '</div>';
  }

  function renderGroup(node, path, depth) {
    var kids = (node.children || []).map(function (c, i) {
      var p = path + '.' + i;
      return c.op ? renderGroup(c, p, depth + 1) : renderCondition(c, p);
    }).join('');
    if (!kids) kids = '<div class="ascender-policy-empty">' + esc(t('No conditions yet. A policy needs at least one.')) + '</div>';
    return '<div class="ascender-policy-group' + (depth ? ' ascender-policy-group--nested' : '') + '" data-b-path="' + path + '">' +
      '<div class="ascender-policy-group__head">' +
      '<label class="pf-v6-c-check pf-m-inline"><input class="pf-v6-c-check__input" type="checkbox" data-b-not' + (node.not ? ' checked' : '') + '><span class="pf-v6-c-check__label">' + esc(t('Not')) + '</span></label> ' +
      select([['and', t('All of these are true')], ['or', t('Any of these is true')]], node.op, 'data-b-group-op aria-label="' + esc(t('Match')) + '"') +
      (depth ? '<button type="button" class="pf-v6-c-button pf-m-plain" data-b-remove aria-label="' + esc(t('Remove group')) + '"><span class="pf-v6-c-button__icon">' + U.ICON.close + '</span></button>' : '') +
      '</div><div class="ascender-policy-group__body">' + kids + '</div>' +
      '<div class="ascender-policy-group__foot">' + button(t('Add condition'), 'data-b-add-cond') + (depth < 4 ? ' ' + button(t('Add group'), 'data-b-add-group') : '') + '</div>' +
      '</div>';
  }

  function datalists() {
    return meta.fields.filter(function (f) { return f.choices && f.choices.length; }).map(function (f) {
      return '<datalist id="policy-choices-' + esc(f.key.replace(/\W/g, '_')) + '">' + f.choices.map(function (c) { return '<option value="' + esc(c) + '"></option>'; }).join('') + '</datalist>';
    }).join('');
  }

  function nodeAt(path) {
    var parts = path.split('.').slice(1), n = tree;
    parts.forEach(function (i) { n = n.children[Number(i)]; });
    return n;
  }
  function parentOf(path) { return nodeAt(path.split('.').slice(0, -1).join('.')); }

  function render() {
    host.innerHTML = renderGroup(tree, 'r', 0) + datalists();
    save();
  }

  var timer = null;
  function save() {
    jsonInput.value = JSON.stringify(tree);
    clearTimeout(timer);
    timer = setTimeout(validate, 300);
  }
  function validate() {
    if (editorInput.value !== 'builder') { preview.hidden = true; return; }
    if (!tree.children || !tree.children.length) { preview.hidden = true; return; }
    U.api('POST', '/api/v2/policies/validate/', { builder: tree }).then(function (res) {
      if (!res.ok || !res.data) return;
      preview.hidden = false;
      lastExpr = res.data.valid ? res.data.expression : '';
      previewText.textContent = res.data.valid ? res.data.expression : res.data.error;
      previewText.classList.toggle('ascender-policy-code--error', !res.data.valid);
    });
  }

  // Edits are read back into the tree; structural changes re-render.
  host.addEventListener('change', function (e) {
    var x = e.target, holder = x.closest('[data-b-path]'); if (!holder) return;
    var node = nodeAt(holder.getAttribute('data-b-path'));
    if (x.hasAttribute('data-b-field')) { node.field = x.value; delete node.operator; delete node.value; delete node.var; delete node.tz; render(); return; }
    if (x.hasAttribute('data-b-op')) {
      var before = operator(field(node.field), node.operator).value;
      node.operator = x.value;
      if (operator(field(node.field), node.operator).value !== before) { delete node.value; render(); return; }
    }
    if (x.hasAttribute('data-b-group-op')) node.op = x.value;
    if (x.hasAttribute('data-b-not')) { node.not = x.checked; if (!node.not) delete node.not; }
    readValues(holder, node);
    save();
  });
  host.addEventListener('input', function (e) {
    var holder = e.target.closest('.ascender-policy-cond'); if (!holder) return;
    readValues(holder, nodeAt(holder.getAttribute('data-b-path')));
    save();
  });
  function readValues(holder, node) {
    if (!holder.classList.contains('ascender-policy-cond')) return;
    var v = $('[data-b-value]', holder), tz = $('[data-b-tz]', holder), va = $('[data-b-var]', holder);
    if (va) node.var = va.value.trim();
    if (tz) node.tz = tz.value.trim() || 'UTC';
    if (v) {
      if (v.hasAttribute('data-b-list')) node.value = v.value.split(',').map(function (s) { return s.trim(); }).filter(Boolean);
      else if (v.hasAttribute('data-b-number')) node.value = v.value === '' ? '' : Number(v.value);
      else node.value = v.value;
    }
    var days = $$('[data-b-day]', holder);
    if (days.length) node.value = days.filter(function (d) { return d.checked; }).map(function (d) { return Number(d.getAttribute('data-b-day')); });
    var from = $('[data-b-from]', holder), to = $('[data-b-to]', holder);
    if (from && to) node.value = { from: Number(from.value), to: Number(to.value) };
  }
  host.addEventListener('click', function (e) {
    var b = e.target.closest('button'); if (!b) return;
    var holder = b.closest('[data-b-path]'); if (!holder) return;
    var path = holder.getAttribute('data-b-path'), node = nodeAt(path);
    if (b.hasAttribute('data-b-add-cond')) { node.children = node.children || []; node.children.push({ field: firstField() }); render(); }
    else if (b.hasAttribute('data-b-add-group')) { node.children = node.children || []; node.children.push({ op: 'or', children: [{ field: firstField() }] }); render(); }
    else if (b.hasAttribute('data-b-remove')) { var parent = parentOf(path); parent.children.splice(Number(path.split('.').pop()), 1); render(); }
  });
  function firstField() { for (var i = 0; i < meta.fields.length; i++) { if (fieldApplies(meta.fields[i])) return meta.fields[i].key; } return meta.fields[0].key; }
  $$('[data-policy-job-type]', form).forEach(function (c) { c.addEventListener('change', function () { if (meta) render(); }); });

  // ------------------------------------------------------------ editor toggle
  $$('[data-policy-editor-choose]', form).forEach(function (b) {
    b.addEventListener('click', function () {
      var mode = b.getAttribute('data-policy-editor-choose');
      if (mode === editorInput.value) return;
      if (mode === 'expression' && lastExpr && !exprInput.value.trim()) exprInput.value = lastExpr;
      editorInput.value = mode;
      $$('[data-policy-editor-choose]', form).forEach(function (o) { var on = o === b; o.classList.toggle('pf-m-selected', on); o.setAttribute('aria-pressed', on ? 'true' : 'false'); });
      host.hidden = mode !== 'builder';
      exprPane.hidden = mode !== 'expression';
      validate();
    });
  });

  // ------------------------------------------------------------ test
  var testBtn = $('[data-policy-test]', form);
  testBtn.addEventListener('click', function () {
    var job = $('[data-policy-test-job]', form).value, out = $('[data-policy-test-result]', form);
    if (!job) { out.innerHTML = ''; return; }
    var body = { job: Number(job) };
    if (editorInput.value === 'builder') body.builder = tree; else body.expression = exprInput.value;
    testBtn.classList.add('pf-m-in-progress'); testBtn.disabled = true;
    U.api('POST', '/api/v2/policies/test/', body).then(function (res) {
      testBtn.classList.remove('pf-m-in-progress'); testBtn.disabled = false;
      var cls, msg;
      if (!res.ok) { cls = 'pf-m-error'; msg = U.errorText(res); }
      else if (res.data.error) { cls = 'pf-m-error'; msg = res.data.error; }
      else if (res.data.violated) { cls = 'pf-m-warning'; msg = t('Job {0} violates this condition.', { 0: job }); }
      else { cls = 'pf-m-success'; msg = t('Job {0} does not violate this condition.', { 0: job }); }
      out.innerHTML = '<div class="pf-v6-c-helper-text"><div class="pf-v6-c-helper-text__item ' + cls + '"><span class="pf-v6-c-helper-text__item-text">' + esc(msg) + '</span></div></div>' +
        (res.ok && res.data.input ? '<details><summary>' + esc(t('Input the condition saw')) + '</summary><pre class="ascender-policy-code ascender-policy-input">' + esc(JSON.stringify(res.data.input, null, 2)) + '</pre></details>' : '');
    });
  });

  U.api('GET', '/api/v2/policies/builder/').then(function (res) {
    if (!res.ok || !res.data) { host.innerHTML = '<p>' + esc(U.errorText(res)) + '</p>'; return; }
    meta = res.data;
    render();
  });
})();
