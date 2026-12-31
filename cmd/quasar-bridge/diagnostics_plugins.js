"use strict";

const plugins = (() => {
  const operations = {
    install: "Установить", configure: "Сохранить настройки", update: "Обновить", rollback: "Откатить",
    enable: "Включить", disable: "Выключить", remove: "Удалить", purge: "Удалить с данными",
    move_up: "Поднять в списке", move_down: "Опустить в списке"
  };
  let inventory, catalog, planID = "", expiryTimer = 0, busy = false, installedTab = false;
  let selectedFile;
  let loadNumber = 0, commandLoad = 0;

  // Discovery and opening #plugins can run concurrently on a first visit.
  // Share the request that issues the session cookie and matching CSRF token.
  let firstInventory;
  function api(path, body) {
    if (path === "installed" && !inventory && !body) {
      if (!firstInventory) {
        firstInventory = request("api/plugins/installed", {mode: "same-origin"}, 15000)
          .finally(() => { firstInventory = undefined; });
      }
      return firstInventory;
    }
    const options = { mode: "same-origin" };
    if (body) {
      options.method = "POST";
      options.headers = { "Content-Type": "application/json", "X-Quasar-CSRF": inventory.csrf_token };
      options.body = JSON.stringify(body);
    }
    return request("api/plugins/" + path, options, body ? 45000 : 15000);
  }

  function button(title, action, style = "") {
    const node = element("button", style, title);
    node.type = "button";
    node.addEventListener("click", action);
    return node;
  }

  function group(style, ...children) {
    const node = element("div", style);
    node.append(...children);
    return node;
  }

  const note = text => element("p", "small muted", text);
  const bytes = n => n < 1024 ? n + " Б" :
    (n / (n < 1048576 ? 1024 : 1048576)).toLocaleString("ru-RU", {maximumFractionDigits: 2}) + (n < 1048576 ? " КиБ" : " МиБ");
  const isBuiltin = pin => pin.repository.startsWith("builtin/") && !pin.repository_id;
  const pinLabel = pin => [pin.repository, pin.tag, pin.commit, pin.path].filter(Boolean).join(" · ");
  const remove = op => op === "remove" || op === "purge";

  // Versions have three unsigned components. Avoid losing precision on long version numbers.
  function newerVersion(next, previous) {
    const before = previous.split(".");
    for (const [i, part] of next.split(".").entries()) {
      if (part !== before[i]) return part.length === before[i].length ? part > before[i] : part.length > before[i].length;
    }
    return false;
  }

  function catalogEntry(source) {
    if (!source.catalog) return;
    return catalog?.entries?.find(card => card.id === source.manifest.id &&
      ((isBuiltin(source.pin) && catalog.default_catalog) ||
       (catalog.default_catalog && inventory?.installed?.some(i => i.source === source && i.migrated_release) &&
        card.repository === "skrashevich/quasar-bridge-plugins") ||
       (card.repository === source.pin.repository && card.repository_id === source.pin.repository_id &&
        card.owner_id === source.pin.owner_id)));
  }

  function reviewNote(card) {
    return note([card.review && "Проверка в каталоге — " + card.review, card.pr && "PR №" + card.pr].filter(Boolean).join(" · "));
  }

  function sourceLabel(source) {
    if (source.file) return "Из файлов";
    if (source.catalog && isBuiltin(source.pin)) return "В комплекте с Bridge";
    return source.catalog ? "Из каталога" : "Напрямую из GitHub";
  }

  function network(manifest) {
    return manifest.uses.network?.length ? "Сеть — " + manifest.uses.network.join(", ") : "Без сети";
  }

  function installInstructions(text, expanded) {
    const box = element("details", "plugin-sample plugin-instructions");
    box.open = expanded;
    const body = element("p", "plugin-value");
    // The manifest is untrusted. Only a standalone HTTPS URL becomes a link.
    for (const [index, line] of text.split("\n").entries()) {
      if (index) body.append("\n");
      if (/^https:\/\/[^\s<>"'\\]+$/i.test(line)) {
        const link = element("a", "text-link", line);
        link.href = line;
        if (link.protocol === "https:" && link.hostname && !link.username && !link.password) {
          link.target = "_blank";
          link.rel = "noopener noreferrer";
          body.append(link);
          continue;
        }
      }
      body.append(line);
    }
    box.append(element("summary", "", "Инструкция автора по установке"), body);
    return box;
  }

  function sourceDetails(source, operation) {
    const {manifest, pin, target, artifact} = source;
    const info = group("plugin-stack",
      group("plugin-row", element("strong", "", sourceLabel(source)), note([manifest.id, manifest.version, manifest.license].join(" · "))),
      element("code", "", pinLabel(pin)),
      element("p", "plugin-value", manifest.summary),
      note([target, artifact.file, bytes(artifact.size)].join(" · ")),
      note("По заявлению автора. " + network(manifest) + ". " +
        (manifest.uses.storage ? "Сохраняет данные на устройстве." : "Не сохраняет данные.")));
    if (artifact.format) {
      const tmp = artifact.storage === "compressed";
      const memory = (artifact.min_memory || 0) + (tmp ? artifact.unpacked_size + 2 * 1024 * 1024 : 0);
      const disk = artifact.size + (tmp ? 0 : artifact.unpacked_size) + 2 * 1024 * 1024;
      const d = inventory.device || {};
      info.append(element("strong", "", "Совместимость и место"),
        note(["Совместимая сборка", d.model, d.gstreamer && "GStreamer " + d.gstreamer].filter(Boolean).join(" · ")),
        note("Для установки с резервом нужно " + bytes(disk) + ". Доступно " + bytes(inventory.free_bytes) + "."),
        note((tmp ? "Распаковка при запуске во временный каталог" : "Распаковка при установке") + " · " + bytes(artifact.unpacked_size)),
        note("Оперативная память с учётом распаковки — от " + bytes(memory) + (d.memory > 0 ? ". Доступно " + bytes(d.memory) : "")));
    }
    const card = catalogEntry(source);
    if (card && card.manifest_sha256 === pin.manifest_sha256 && (card.review || card.pr)) info.append(reviewNote(card));
    if (!source.catalog) {
      info.append(element("p", "plugin-warning", "Сторонняя программа вне каталога. Проверьте автора и выбранную версию перед установкой."));
    }
    if (manifest.install_instructions) {
      info.append(installInstructions(manifest.install_instructions, operation === "install" || operation === "update"));
    }
    return info;
  }

  function risk() {
    const who = inventory.uid === 0 ? "root (UID 0)" : "UID " + inventory.uid;
    return group("plugin-warning", element("strong", "", "Без изоляции · " + who),
      "Программа запускается с теми же правами, что и Bridge. Она может читать и менять доступные ему файлы, включая настройки и ключи, и передавать данные по сети. " +
      "Голосовые команды и запросы модели запускают включённые действия без дополнительного подтверждения.");
  }

  function render() {
    const cards = byId("plugin-cards");
    cards.replaceChildren();
    const installed = inventory?.installed || [];
    byId("plugin-installed").textContent = "Установленные · " + installed.length;
    for (const [id, active] of [["plugin-catalog", !installedTab], ["plugin-installed", installedTab]]) {
      byId(id).setAttribute("aria-pressed", String(active));
      byId(id).classList.toggle("primary", active);
    }
    byId("plugin-refresh").textContent = installedTab ? "Обновить список" : "Обновить каталог";
    byId("plugin-voice").hidden = inventory?.alice_enabled === false;
    byId("plugin-voice").disabled = !inventory?.voice;
    if (!inventory) return;
    byId("plugin-status").textContent = [
      !installedTab && catalog?.status, inventory.ecosystem && "Экосистема — " + inventory.ecosystem, inventory.free_bytes >= 0 && "Свободно на устройстве " + bytes(inventory.free_bytes),
      installedTab && installed.length > 1 && "При совпадении фраз первым сработает расширение выше в списке."
    ].filter(Boolean).join(" · ");
    const query = byId("plugin-search").value.trim().toLocaleLowerCase("ru-RU");
    const rows = installedTab ? installed : (catalog?.entries || []);
    rows.forEach((item, index) => {
      const m = installedTab ? item.source.manifest : item;
      const repo = installedTab ? item.source.pin.repository : item.repository;
      const current = installed.find(p => p.source.manifest.id === m.id);
      const example = installedTab && item.bindings?.find(b => b.prefixes?.length)?.prefixes[0];
      if (![m.name, m.id, repo, m.summary, m.ecosystems, example].join(" ").toLocaleLowerCase("ru-RU").includes(query)) return;
      const card = element("article", "surface plugin-card");
      const badge = current ? (current.problem ? "Недоступно" : current.enabled ? "Включено" : "Выключено") : isBuiltin(item) ? "В комплекте" : "Каталог";
      const title = group("", element("h3", "plugin-value", m.name), note(repo));
      card.append(group("plugin-row", title, element("span", current?.enabled && !current.problem ? "badge pending" : "badge", badge)),
        element("p", "plugin-value", m.summary));
      if (!installedTab && (item.review || item.pr)) card.append(reviewNote(item));
      if (current) {
        const entry = catalogEntry(current.source);
        if (entry && newerVersion(entry.version, current.source.manifest.version)) {
          card.append(element("p", "plugin-sample", "Доступно обновление " + current.source.manifest.version + " → " + entry.version));
        } else if (!installedTab && !entry) {
          card.append(note("Этот ID уже занят расширением из другого источника."));
        }
      }
      if (example) card.append(element("p", "plugin-sample", "«" + example + "…»"));
      if (installedTab && item.problem) card.append(element("p", "small error-text", item.problem));
      const info = installedTab ? [m.version, item.source.target, bytes(item.source.artifact.size)] : [m.version, ...(item.targets || [])].filter(Boolean);
      if (m.ecosystems?.length) info.push(m.ecosystems.join(", "));
      if (installedTab && installed.length > 1) info.unshift("№ " + (index + 1));
      card.append(group("plugin-row", note(info.join(" · ")), current
        ? button("Управление", () => manage(current))
        : button("Подробнее", () => resolve({catalog_id: m.id}))));
      cards.append(card);
    });
    if (!cards.childElementCount) cards.append(element("p", "empty-state", query ? "Ничего не нашли. Измените запрос."
      : installedTab ? "Выберите расширение в каталоге или добавьте его из GitHub."
      : "В каталоге пока нет расширений. Обновите каталог или добавьте программу из GitHub."));
  }

  async function load(refresh = false) {
    const number = ++loadNumber;
    byId("plugin-add").disabled = byId("plugin-files").disabled = byId("plugin-refresh").disabled = true;
    byId("plugin-cards").inert = true;
    message("plugin-message", refresh ? "Обновляем каталог…" : "Загружаем расширения…");
    try {
      const data = await api("installed");
      if (number !== loadNumber) return;
      inventory = data;
      const entries = await api(refresh ? "refresh" : "catalog", refresh ? {} : undefined);
      if (number !== loadNumber) return;
      catalog = entries;
      if (!refresh && !installedTab && entries.refresh_due && state.page === "plugins") {
        syncPanels(inventory);
        // Show the last known catalog immediately, even when GitHub is offline.
        render();
        byId("plugin-cards").inert = false;
        byId("plugin-add").disabled = byId("plugin-files").disabled = false;
        message("plugin-message", "Обновляем каталог…");
        try {
          const updated = await api("refresh", {});
          if (number !== loadNumber) return;
          catalog = updated;
          refresh = true;
        } catch (error) {
          if (number !== loadNumber) return;
          message("plugin-message", "Не удалось обновить каталог. Показываем сохранённые расширения. " + error.message, true);
          return;
        }
      }
      // A refresh can revoke installed packages and change the routing revision.
      if (refresh) {
        const latest = await api("installed");
        if (number !== loadNumber) return;
        inventory = latest;
      }
      if (state.page === "plugins") syncPanels(inventory);
      if (settingsFor && state.page === "plugins") {
        const item = inventory.installed.find(i => i.source.manifest.id === settingsFor);
        settingsFor = undefined;
        if (item) configure("configure", item.source, undefined, item);
      }
      message("plugin-message", inventory.problem, Boolean(inventory.problem));
    } catch (error) {
      if (number === loadNumber) message("plugin-message", error.message, true);
    } finally {
      if (number === loadNumber) {
        byId("plugin-add").disabled = byId("plugin-files").disabled = !inventory;
        byId("plugin-refresh").disabled = false;
        byId("plugin-cards").inert = false;
        render();
      }
    }
  }

  async function showCommands() {
    const number = ++commandLoad;
    const list = byId("plugin-commands-list");
    const section = byId("plugin-commands");
    section.hidden = true;
    try {
      const data = await api("installed");
      if (number !== commandLoad) return;
      list.replaceChildren();
      for (const item of data.installed || []) {
        if (!item.enabled || item.problem) continue;
        const manifest = item.source.manifest;
        for (const binding of item.bindings || []) {
          const row = element("li", "command-row");
          const description = ["p." + manifest.id + "." + binding.action, ...(binding.prefixes || []), wakeLabel(binding), binding.classifier_hint].filter(Boolean).join(" · ");
          row.append(group("rule-copy", element("strong", "", manifest.name + " · " + manifest.actions[binding.action].title),
            element("span", "", description)), button("Настройки", () => {
            installedTab = true;
            byId("plugin-search").value = manifest.id;
            location.hash = "#plugins";
          }, "quiet"));
          list.append(row);
        }
      }
      section.hidden = !list.childElementCount;
    } catch (_) {
      // Manual routing remains usable on a host without the plugin service.
    }
  }

  function show(title, ...nodes) {
    const dialog = byId("plugin-dialog");
    clearTimeout(expiryTimer);
    message("plugin-error");
    message("plugin-progress");
    byId("plugin-title").textContent = title;
    byId("plugin-content").replaceChildren(...nodes);
    if (!dialog.open) dialog.showModal();
    byId("plugin-title").focus();
    dialog.scrollTop = 0;
  }

  async function run(label, operation) {
    if (busy) return;
    busy = true;
    byId("plugin-content").inert = byId("plugin-close").disabled = true;
    message("plugin-error");
    message("plugin-progress", label);
    try {
      await operation();
    } catch (error) {
      const advice = [409, 410].includes(error.status) ? " Закройте окно, обновите список и составьте план заново." : "";
      message("plugin-error", error.message + advice, true);
      byId("plugin-error").scrollIntoView({block: "nearest"});
    } finally {
      busy = false;
      message("plugin-progress");
      byId("plugin-content").inert = byId("plugin-close").disabled = false;
      if (state.page !== "plugins") close();
      else byId("plugin-code")?.focus();
    }
  }

  async function cancel() {
    clearTimeout(expiryTimer);
    if (!planID) return;
    const id = planID;
    planID = "";
    try { await api("cancel", {plan_id: id}); }
    catch (error) { if (error.status !== 410) throw error; }
  }

  function close() {
    if (busy || !byId("plugin-dialog").open) return;
    byId("plugin-dialog").close();
    selectedFile = undefined;
    byId("plugin-content").replaceChildren();
    cancel().catch(error => message("plugin-message", error.message, true));
  }

  function form(submit) {
    const node = element("form", "plugin-stack");
    node.addEventListener("submit", event => { event.preventDefault(); submit(); });
    return node;
  }

  function field(title, input) {
    const label = element("label", input.type === "checkbox" ? "switch-label" : "");
    if (input.type === "checkbox") label.append(input, title);
    else label.append(title, input);
    return label;
  }

  function actions(title, back) {
    const row = group("dialog-actions");
    if (back) row.append(button("Назад", back, "quiet"));
    const submit = element("button", "primary", title);
    submit.type = "submit";
    row.append(submit);
    return row;
  }

  function voiceSettings() {
    const current = inventory.voice;
    const provider = inventory.installed.find(i => i.enabled && !i.problem && i.service_key &&
      i.providers?.includes("stt") && !i.source.manifest.uses.network.length);
    const manifest = provider?.source.manifest;
    const words = element("datalist");
    words.id = "voice-word-options";
    for (const word of Object.keys(inventory.wake_words || {})) words.append(new Option(word, word));
    const rows = element("div", "plugin-stack");
    const choices = new Map();
    function controls(rule, custom) {
      const row = element("div", "plugin-stack");
      const mode = element("select"), language = element("select");
      const word = element("input");
      if (custom) {
        word.required = true;
        word.maxLength = 128;
        word.setAttribute("list", words.id);
        word.value = rule.word || "";
        row.append(field("Слово активации или ID источника", word));
      }
      for (const [id, label] of [["yandex", "Яндекс — штатное распознавание"],
        ["local", "На колонке — текст можно отправлять"],
        ["offline", "Автономно — только локальные команды"]]) mode.add(new Option(label, id));
      mode.value = rule.mode;
      for (const lang of new Set([...(manifest?.stt.languages || []), rule.language]))
        language.add(new Option(({ru: "Русский", en: "Английский", uk: "Украинский"})[lang] || lang, lang));
      language.value = rule.language;
      const info = note("");
      const update = () => {
        language.disabled = mode.value === "yandex";
        info.textContent = {
          yandex: "Звук запроса передаётся Яндексу.",
          local: "Звук остаётся на колонке. Текст запроса, контекст и ответ могут попасть в облачные сервисы.",
          offline: "Доступны только действия плагинов без заявленного доступа к сети. Без локального синтеза ответа вслух не будет."
        }[mode.value];
      };
      mode.addEventListener("change", update);
      update();
      row.append(field(custom ? "Режим" : "По умолчанию", mode), field("Язык", language), info);
      const read = () => ({mode: mode.value, language: language.value, ...(custom ? {word: word.value.trim()} : {})});
      if (custom) {
        choices.set(row, read);
        row.append(button("Удалить правило", () => { choices.delete(row); row.remove(); }, "quiet"));
      }
      return {row, read};
    }
    const base = controls(current, false);
    const add = rule => rows.append(controls(rule, true).row);
    (current.rules || []).forEach(add);
    const editor = form(() => run("Сохраняем настройки…", async () => {
      const policy = {...base.read(), rules: [...choices.values()].map(read => read())};
      for (const rule of [policy, ...policy.rules]) {
        if (rule.mode !== "yandex" && !manifest?.stt.languages.includes(rule.language))
          throw new Error("Выберите язык доступного локального плагина или верните штатное распознавание.");
      }
      inventory.voice = await api("voice", policy);
      show("Настройки распознавания сохранены", note("Голосовое подключение откроется заново при следующем запросе."), button("Готово", close, "primary"));
    }));
    editor.append(element("strong", "", manifest ? "Локальное распознавание · " + manifest.name : "Нет активного локального распознавателя"),
      note(manifest ? "Если плагин недоступен, Bridge не передаст звук в облако." : "Установите плагин без сетевых доступов и разрешите ему распознавать речь."),
      base.row, element("strong", "", "Отдельные правила"), note("Сначала проверяется ID источника, затем слово активации, если прошивка передаёт его. Для остальных запросов действует режим по умолчанию."),
      words, rows, button("Добавить правило", () => add({...base.read(), mode: "local"}), "quiet"),
      note("Чтобы полностью отключить голосовое соединение с Яндексом, выберите автономный режим для всех слов. Сохранение прервёт текущий диалог."),
      actions("Сохранить настройки"));
    show("Распознавание речи", editor);
  }

  function localFiles(previous) {
    const input = element("input");
    input.type = "file";
    input.multiple = true;
    input.required = true;
    const editor = form(() => resolve({}, previous, () => localFiles(previous), Array.from(input.files)));
    editor.append(field("Файлы расширения", input),
      note("Если скачали ZIP из GitHub Actions, распакуйте его. Выберите plugin.json и файлы из той же папки. Пакеты .tar.gz оставьте целыми. Bridge выберет файл для вашей колонки. Передача программы начнётся после подтверждения."),
      actions("Проверить расширение", previous ? () => manage(previous) : close));
    show("Установка из файлов", editor);
  }

  function github(input = "", tree = false) {
    const repository = element("input");
    repository.required = true;
    repository.autocapitalize = "none";
    repository.spellcheck = false;
    repository.placeholder = "owner/repo";
    repository.value = input;
    const mode = element("select");
    mode.append(new Option("Последний стабильный релиз", "release"), new Option("Текущий коммит основной ветки", "tree"));
    mode.value = tree ? "tree" : "release";
    repository.addEventListener("input", () => { mode.disabled = /\/(releases\/tag|tree)\//.test(repository.value); });
    const editor = form(() => resolve({repository: repository.value.trim(), tree: !mode.disabled && mode.value === "tree"}));
    editor.append(field("Публичный репозиторий GitHub", repository),
      note("Укажите owner/repo или ссылку на выпуск либо папку в точном коммите. Если в репозитории несколько расширений, выберите нужное на следующем шаге."),
      field("Если версия не указана", mode), risk(), actions("Разобрать ссылку"));
    show("Установка из GitHub", editor);
    repository.focus();
  }

  function choosePlugin(body, choices) {
    const picker = element("select");
    for (const {label, url} of choices) picker.append(new Option(label, url));
    const reopen = () => show("Выберите расширение", editor);
    const editor = form(() => resolve({repository: picker.value}, undefined, reopen));
    editor.append(element("code", "plugin-value", body.repository),
      note(body.tree ? "Найдены папки с plugin.json. Будет установлено одно расширение из выбранной папки."
        : "Для каждого расширения показан его последний стабильный выпуск."),
      field(body.tree ? "Папка расширения" : "Выпуск расширения", picker),
      actions("Проверить расширение", () => github(body.repository, body.tree)));
    reopen();
  }

  function resolve(body, previous, back, files) {
    if (!byId("plugin-dialog").open) show("Выбор расширения", note("Получаем сведения о версии из каталога."));
    run("Проверяем манифест и платформу…", async () => {
      selectedFile = undefined;
      if (files) {
        const manifests = files.filter(f => f.name === "plugin.json");
        if (manifests.length !== 1 || manifests[0].size > 65536) throw new Error("Выберите один plugin.json размером до 64 КиБ.");
        body.manifest = new TextDecoder("utf-8", {fatal: true, ignoreBOM: true}).decode(await manifests[0].arrayBuffer());
      }
      const result = await api("resolve", body);
      if (files) {
        const {file, size} = result.source.artifact;
        const matching = files.filter(f => f.name === file && f.size === size);
        if (matching.length !== 1) throw new Error("Выберите вместе с plugin.json файл " + file + " (" + bytes(size) + ").");
        selectedFile = matching[0];
      }
      if (result.choices) {
        choosePlugin(body, result.choices);
        return;
      }
      if (previous && result.source.manifest.id !== previous.source.manifest.id) {
        throw new Error("В новой версии изменился ID расширения.");
      }
      if (previous && !newerVersion(result.source.manifest.version, previous.source.manifest.version)) {
        const warning = result.source.manifest.version === previous.source.manifest.version &&
          result.source.artifact.sha256 !== previous.source.artifact.sha256;
        if (warning) throw new Error("Содержимое файла изменилось без изменения версии. Обновление остановлено.");
        show("Нет новой версии", note("Установлена версия " + previous.source.manifest.version + "."),
          button("Назад", () => manage(previous)));
        return;
      }
      configure(previous ? "update" : "install", result.source, result.source_id, previous, back);
    });
  }

  function setting(spec, value = spec.default) {
    const node = element(spec.type === "choice" ? "select" : "input");
    switch (spec.type) {
      case "secret":
        node.type = "password";
        node.autocomplete = "new-password";
        node.maxLength = 4096;
        break;
      case "choice":
        for (const option of spec.options) node.append(new Option(option, option));
        node.value = value;
        node.required = true;
        break;
      case "integer":
        node.type = "number";
        node.min = "-2147483648";
        node.max = "2147483647";
        node.required = true;
        node.value = value;
        break;
      case "boolean":
        node.type = "checkbox";
        node.checked = value;
        break;
      default:
        node.value = value;
        node.autocomplete = "off";
    }
    return node;
  }

  function parameterInput(param, value) {
    const input = setting({...param, type: param.enum ? "choice" : param.type, options: param.enum},
      value ?? param.enum?.[0] ?? (param.type === "integer" ? param.minimum ?? 0 : ""));
    if (param.minimum !== undefined) input.min = param.minimum;
    if (param.maximum !== undefined) input.max = param.maximum;
    if (param.type === "string") input.maxLength = 512;
    return input;
  }

  const readInputs = inputs => Object.fromEntries(Array.from(inputs, ([key, input]) =>
    [key, input.type === "checkbox" ? input.checked : input.type === "number" ? input.valueAsNumber : input.value]));

  function wakeLabel(binding) {
    if (!binding?.wake_words?.length) return "";
    return "После «" + binding.wake_words.join("» или «") + "»" + (binding.prefixes?.length ? "" : " — любая фраза");
  }

  const dialogueLabels = {
    preserve: "Сохранить тему",
    append: "Добавить фразу и ответ",
    reset: "Завершить диалог"
  };

  function dialogueEditor(row, id, spec, previous) {
    const author = spec.dialogue || "preserve";
    const mode = element("select");
    mode.append(new Option("По умолчанию · " + dialogueLabels[author], ""));
    for (const [key, label] of Object.entries(dialogueLabels)) mode.append(new Option(label, key));
    if (Object.hasOwn(previous?.dialogue_overrides || {}, id)) mode.value = previous.dialogue_overrides[id];
    const allow = element("input");
    allow.type = "checkbox";
    allow.checked = previous?.append_actions?.includes(id) || false;
    const consent = field("Разрешить добавление в контекст модели", allow);
    const help = note("");
    const update = () => {
      const selected = mode.value || author;
      consent.hidden = selected !== "append";
      help.hidden = selected === "preserve";
      help.textContent = selected === "reset" ? "После успешной команды Bridge забудет текущую тему на этой колонке." :
        "Следующий запрос может передать фразу и ответ внешней модели. Без разрешения Bridge только сохранит прежнюю тему.";
    };
    mode.addEventListener("change", update);
    update();
    row.append(field("Диалог после команды", mode), consent, help);
    row.readDialogue = () => ({id, mode: mode.value, append: !consent.hidden && allow.checked});
  }

  function actionEditor(id, spec, binding, install, reorder, previous) {
    const params = new Map();
    const active = element("input");
    active.type = "checkbox";
    active.checked = Boolean(binding || install && (spec.prefixes?.length || spec.wake_words?.length));
    const row = group("plugin-stack plugin-rule");
    const heading = group("plugin-row", field(element("strong", "", spec.title), active));
    if (reorder) {
      const up = button("↑", () => {
        row.previousElementSibling.before(row);
        reorder();
        active.focus();
      }, "plugin-up");
      const down = button("↓", () => {
        row.nextElementSibling.after(row);
        reorder();
        active.focus();
      }, "plugin-down");
      up.setAttribute("aria-label", "Выше — " + spec.title);
      down.setAttribute("aria-label", "Ниже — " + spec.title);
      heading.append(group("actions", up, down));
    }
    const initial = binding || spec;
    const mode = element("select");
    mode.append(new Option("Только фраза", "phrase"), new Option("Только слово активации", "wake"),
      new Option("Слово активации и фраза", "both"));
    mode.value = initial.wake_words?.length ? (initial.prefixes?.length ? "both" : "wake") : "phrase";
    const lines = input => input.value.split("\n").map(s => s.trim()).filter(Boolean);
    const words = element("textarea");
    words.rows = 2;
    words.placeholder = "джарвис";
    words.value = (initial.wake_words || []).join("\n");
    const help = note("");
    const choices = group("actions");
    const wordGroup = group("plugin-stack", field("ID слов активации, по одному на строку", words), choices, help,
      note("В station-wakeword включите слово, действие alice и передачу метки tag_alice_wakeword. Регистр ID важен."));
    const prefixes = element("textarea");
    prefixes.rows = 2;
    prefixes.value = (initial.prefixes || []).join("\n");
    const phraseLabel = field(spec.exact ? "Точные фразы, по одной на строку" : "Начало фразы, по одному варианту на строку", prefixes);
    const ai = element("input");
    ai.type = "checkbox";
    ai.checked = Boolean(binding?.classifier_hint);
    const hint = element("textarea");
    hint.rows = 2;
    hint.value = binding?.classifier_hint || spec.classifier_hint || "";
    const hintLabel = field("Подсказка для классификатора", hint);
    const aiLabel = field("Разрешить выбор моделью", ai);
    const update = () => {
      const scoped = mode.value !== "phrase";
      mode.disabled = !active.checked;
      wordGroup.hidden = !scoped;
      words.disabled = !active.checked || !scoped;
      words.required = !words.disabled;
      help.textContent = mode.value === "wake"
        ? "Действие получит любой обычный запрос после выбранного слова, даже команду плееру."
        : "Нужны и выбранное слово, и совпадение фразы. Иначе работают обычные правила.";
      phraseLabel.hidden = mode.value === "wake";
      prefixes.disabled = !active.checked || phraseLabel.hidden;
      prefixes.required = !prefixes.disabled && (scoped || !ai.checked);
      words.setCustomValidity(words.required && !lines(words).length ? "Укажите ID слова активации." : "");
      prefixes.setCustomValidity(prefixes.required && !lines(prefixes).length ? "Укажите хотя бы одну фразу." : "");
      aiLabel.hidden = scoped;
      ai.disabled = !active.checked || scoped;
      hintLabel.hidden = scoped || !ai.checked;
      hint.disabled = !active.checked || hintLabel.hidden;
      hint.required = !hint.disabled;
      for (const input of params.values()) input.disabled = !active.checked;
      for (const choice of choices.children) choice.disabled = words.disabled || lines(words).includes(choice.value);
    };
    for (const [id, available] of Object.entries(inventory.wake_words || {})) {
      const choice = button("+ " + id + (available ? "" : " (неактивно)"), () => {
        words.value = [...lines(words), id].join("\n");
        update();
        words.focus();
      }, "quiet plugin-value");
      choice.value = id;
      choices.append(choice);
    }
    choices.hidden = !choices.childElementCount;
    for (const input of [active, ai, mode]) input.addEventListener("change", update);
    for (const input of [words, prefixes]) input.addEventListener("input", update);
    row.append(heading, note("Пример — «" + spec.example + "»"));
    if (spec.effect === "write") row.append(element("p", "small error-text", "Это действие может изменить данные или состояние устройства."));
    row.append(field("Условие вызова", mode), wordGroup, phraseLabel);
    if (spec.classifier_hint) row.append(element("p", "small plugin-value", "Подсказка автора — " + spec.classifier_hint));
    for (const [key, param] of Object.entries(spec.parameters || {})) {
      const stored = binding?.arguments || spec.voice_arguments || {};
      const input = parameterInput(param, Object.hasOwn(stored, key) ? stored[key] : undefined);
      params.set(key, input);
      row.append(field(param.label + " для этой фразы", input));
    }
    update();
    row.append(aiLabel, hintLabel);
    dialogueEditor(row, id, spec, previous);
    row.readBinding = () => active.checked ? [{
      action: id, ...(params.size ? {arguments: readInputs(params)} : {}),
      prefixes: mode.value === "wake" ? [] : lines(prefixes),
      ...(mode.value === "phrase" ? {} : {wake_words: lines(words)}),
      classifier_hint: !ai.disabled && ai.checked ? hint.value.trim() : ""
    }] : [];
    return row;
  }

  const eventLabels = {
    "listening.started": "Начало прослушивания", "listening.finished": "Конец прослушивания",
    "speech.started": "Начало ответа", "speech.finished": "Конец ответа", "media.changed": "Состояние плеера изменилось"
  };
  const providerLabels = {
    classifier: "Классификация — получает фразу и описания разрешённых команд, выбирает маршрут. Включите в разделе «Маршрутизация»",
    llm: "Модель — получает диалог и список инструментов, может вызывать их",
    tts: "Озвучивание — получает текст ответа",
    stt: "Распознавание речи — получает аудио для расшифровки",
    memory: "Память — получает вопросы и ответы, может сохранять их"
  };

  // Catalog players predating service_name can store their source names in
  // a binding. Only combine identical lists, never rewrite independent rules.
  const inlineSource = /\{music_source:([^{}]+)\}$/;
  function sourceNamesFor(bindings) {
    const names = new Set((bindings || []).flatMap(b => b.prefixes || [])
      .map(p => p.match(inlineSource)?.[1]).filter(Boolean));
    return names.size === 1 ? [...names][0] : "";
  }

  function configure(operation, source, sourceID, previous, back) {
    const m = source.manifest;
    const inlineNames = m.media ? sourceNamesFor(previous?.bindings) : "";
    const voiceNames = inlineNames && !m.settings?.service_name ? setting({type: "string"}, inlineNames) : null;
    const settings = new Map();
    const clearSecrets = new Map();
    const grants = {events: [], providers: []};
    const rules = group("plugin-stack");
    const tools = new Map();
    const editor = form(() => {
      const values = [];
      for (const [id, input] of settings) {
        if (input.type === "password" && !input.value && !clearSecrets.get(id)?.checked) continue;
        values.push([id, input.type === "checkbox" ? input.checked : input.type === "number" ? input.valueAsNumber : input.value]);
      }
      const selected = key => grants[key].filter(([, input]) => input.checked).map(([id]) => id);
      const bindings = Array.from(rules.children).flatMap(row => row.readBinding());
      if (voiceNames && voiceNames.value !== inlineNames) {
        const names = voiceNames.value.split(",").map(s => s.trim()).filter(Boolean).join(",");
        for (const b of bindings) {
          b.prefixes = b.prefixes.map(p => p.replace(inlineSource, () => "{music_source:" + names + "}"));
        }
      }
      const dialogue = Array.from(rules.children, row => row.readDialogue());
      review(operation, m.id, reopen, {source_id: sourceID, autostart: !!grants.autostart?.checked,
        ...(grants.platform?.checked ? {platform: {
          endpoints: grants.endpoints.value.split(/\s+/).filter(Boolean),
          microphone: !!grants.microphone?.checked, native: !!grants.native?.checked
        }} : {}),
        dialogue_overrides: Object.fromEntries(dialogue.filter(d => d.mode).map(d => [d.id, d.mode])),
        append_actions: dialogue.filter(d => d.append).map(d => d.id),
        context: !!grants.context?.checked, events: selected("events"), providers: selected("providers"), settings: Object.fromEntries(values), bindings, disabled_tools: [...tools].filter(([, input]) => !input.checked).map(([id]) => id)});
    });
    const reopen = () => show(m.name, editor);
    editor.append(sourceDetails(source, operation));
    const reviewLabel = {
      install: "Проверить перед установкой",
      update: "Проверить перед обновлением",
      configure: "Проверить изменения"
    };
    if (m.service) {
      editor.append(note("Фоновая служба. Изменение настроек остановит текущий процесс. Если включён автозапуск, служба запустится снова."));
      if (m.panel) editor.append(note("Раздел панели — " + m.panel.title));
    }
    if (m.media) editor.append(note("Активный плеер сможет принимать общие команды вроде «пауза» и «дальше»."));
    if (m.playback) editor.append(note(m.media ? "Расширение может управлять воспроизведением на колонке голосом и из панели, а также продолжать очередь по завершении трека." : "Расширение может запускать аудио по ссылке на колонке во время ответа."));
    const option = (label, checked) => {
      const input = element("input");
      input.type = "checkbox";
      input.checked = !!checked;
      editor.append(field(label, input));
      return input;
    };
    if (m.autostart) grants.autostart = option("Запускать вместе с Bridge", previous ? previous.autostart : true);
    if (m.platform) {
      const spec = m.platform;
      editor.append(element("h3", "", "Адаптер колонки"),
        note(spec.device_models.join(", ") + " · " + spec.mode + " · " + spec.capabilities.join(", ")));
      if (operation === "configure") {
        grants.platform = option("Принимать запросы от этой колонки и выполнять команды", previous?.platform);
        grants.endpoints = element("textarea");
        grants.endpoints.value = (previous?.platform?.endpoints || []).join("\n");
        editor.append(field("Имена из инструкции адаптера, до " + spec.max_devices + ". Каждое с новой строки", grants.endpoints),
          note("Используйте локальные имена. Не вводите серийные номера или токены."));
        if (spec.capabilities.includes("input.pcm")) grants.microphone = option("Принимать звук с микрофона для распознавания", previous?.platform?.microphone);
        if (spec.capabilities.includes("native.forward")) grants.native = option("Передавать команды штатному помощнику этой колонки", previous?.platform?.native);
      } else {
        editor.append(note("После установки, обновления или отката откройте настройки и разрешите подключение колонки. До привязки адаптер не запустится."));
      }
    }
    if (m.context) grants.context = option("Передавать контекст запроса — источник, идентификаторы, обращение и начало фразы", previous?.context);
    if (m.events?.length) {
      editor.append(element("h3", "", "События без текста запросов"));
      for (const id of m.events) grants.events.push([id, option(eventLabels[id], previous?.events?.includes(id))]);
    }
    if (m.providers?.length) {
      editor.append(element("h3", "", "Участие в диалоге"), note("Для каждой роли можно включить одно расширение. Разрешайте доступ только доверенным разработчикам."));
      for (const id of m.providers) grants.providers.push([id, option(providerLabels[id], previous?.providers?.includes(id))]);
      if (m.stt) editor.append(note("Языки распознавания — " + m.stt.languages.join(", ") + (inventory.alice_enabled === false ? ". После установки проверьте запись в настройках плагина." : ". После установки проверьте запись и выберите режим в разделе «Распознавание речи».")));
    }
    if (operation === "update") {
      const old = previous.source.manifest;
      const lost = (previous.bindings || []).filter(b => !Object.hasOwn(m.actions, b.action)).map(b => old.actions[b.action].title);
      editor.append(element("p", "notice", "Обновление с версии " + old.version + " до " + m.version + ". " +
        "Новые действия выключены." + (lost.length ? " Больше недоступны — " + lost.join(", ") + "." : "")));
    }
    if (Object.keys(m.settings || {}).length) {
      editor.append(element("h3", "", "Настройки"), note("Секретные поля скрыты после сохранения. На устройстве настройки хранятся без шифрования и доступны коду расширений."));
      for (const [id, spec] of Object.entries(m.settings)) {
        let value = Object.hasOwn(previous?.settings || {}, id) ? previous.settings[id] : spec.default;
        if (operation === "update" && inlineNames && !previous.source.manifest.settings?.service_name) {
          const [name, ...aliases] = inlineNames.split(",").map(s => s.trim());
          if (id === "service_name") value = name;
          if (id === "service_aliases") value = aliases.join(", ");
        }
        const input = setting(spec, value);
        settings.set(id, input);
        editor.append(field(spec.label, input));
        if (spec.type === "secret" && previous?.secret_set?.[id]) {
          input.placeholder = "Задано. Оставьте пустым, чтобы сохранить";
          const clear = option("Удалить сохранённое значение поля «" + spec.label + "»", false);
          clear.addEventListener("change", () => { input.value = ""; input.disabled = clear.checked; });
          clearSecrets.set(id, clear);
        }
      }
    }
    if (voiceNames) {
      voiceNames.maxLength = 48;
      voiceNames.required = true;
      voiceNames.pattern = "[^{}]*[^{},\\s][^{}]*";
      editor.append(field("Название сервиса в конце команды и его варианты через запятую", voiceNames));
    }
    if (m.platform) {
      editor.append(actions(reviewLabel[operation], previous ? () => manage(previous) : back || close));
      reopen();
      return;
    }
    editor.append(element("h3", "", "Действия и фразы"),
      note("Сначала проверяются действия со словом активации. При совпадении обычных фраз важен порядок действий. " + (inventory.classifier_enabled
        ? "Классификатор включён." : "Выбор моделью будет работать только после включения классификатора в разделе «Маршрутизация».")));
    editor.append(note("Диалог после команды определяет, что запомнит модель. По умолчанию действует настройка автора. Сохранить тему — продолжить разговор без этой команды. Кнопки панели и инструменты модели работают независимо от этой настройки."));
    const saved = new Map((previous?.bindings || []).map(b => [b.action, b]));
    // Offer the new templates in the update review for actions still
    // using their original defaults. Keep edited or disabled actions intact.
    if (operation === "update" && m.media && m.settings?.service_name && !previous.source.manifest.settings?.service_name) {
      for (const [id, b] of saved) {
        const old = previous.source.manifest.actions[id]?.prefixes;
        const next = m.actions[id]?.prefixes;
        if (!old?.length || !next?.length) continue;
        const plain = (b.prefixes || []).filter(p => !inlineNames || !inlineSource.test(p));
        if (JSON.stringify(plain) === JSON.stringify(old)) saved.set(id, {...b, prefixes: next});
      }
    }
    const ids = [...new Set([...saved.keys(), ...Object.keys(m.actions)])].filter(id => Object.hasOwn(m.actions, id));
    const reorder = () => {
      for (const row of rules.children) {
        row.querySelector(".plugin-up").disabled = row === rules.firstElementChild;
        row.querySelector(".plugin-down").disabled = row === rules.lastElementChild;
      }
    };
    for (const id of ids) rules.append(actionEditor(id, m.actions[id], saved.get(id), operation === "install", ids.length > 1 && reorder, previous));
    if (ids.length > 1) reorder();
    editor.append(rules);
    for (const [id, spec] of Object.entries(m.actions)) {
      if (!spec.tool) continue;
      if (!tools.size) editor.append(element("h3", "", "Инструменты модели"),
        note("Разрешите модели вызывать действия во время диалога. Эти разрешения не зависят от голосовых фраз и классификатора."));
      const input = element("input");
      input.type = "checkbox";
      input.checked = !previous || Boolean(previous.source.manifest.actions[id]?.tool && !previous.disabled_tools?.includes(id));
      tools.set(id, input);
      editor.append(group("plugin-rule", field(spec.title, input), note(spec.tool)));
    }
    editor.append(actions(reviewLabel[operation], previous ? () => manage(previous) : back || close));
    reopen();
  }

  function summary(item) {
    const m = item.source.manifest;
    const info = group("plugin-stack");
    const settings = Object.entries(item.settings || {}).map(([id, value]) =>
      (Object.hasOwn(m.settings || {}, id) ? m.settings[id].label : id) + " — " + (typeof value === "boolean" ? value ? "да" : "нет" : JSON.stringify(value)));
    for (const [id, set] of Object.entries(item.secret_set || {})) settings.push(m.settings[id].label + (set ? " — задано" : " — не задано"));
    if (m.autostart) settings.push(item.autostart ? "Автозапуск включён" : "Автозапуск выключен");
    if (item.context) settings.push("Передавать контекст запроса");
    if (m.playback) settings.push("Воспроизведение аудио по ссылке");
    if (m.media) settings.push("Управление активным плеером");
    for (const id of item.events || []) settings.push(eventLabels[id]);
    for (const id of item.providers || []) settings.push(providerLabels[id]);
    if (settings.length) info.append(element("p", "plugin-value", settings.join("\n")));
    const dialogueSummary = id => {
      const override = Object.hasOwn(item.dialogue_overrides || {}, id) && item.dialogue_overrides[id];
      const selected = override || m.actions[id]?.dialogue || "preserve";
      if (selected === "append" && !item.append_actions?.includes(id)) return "Сохранить тему · добавление не разрешено";
      return dialogueLabels[selected] + (override ? " (ваш выбор)" : "");
    };
    for (const b of item.bindings || []) {
      const action = Object.hasOwn(m.actions || {}, b.action) ? m.actions[b.action] : {title: b.action};
      const details = [...(b.wake_words?.length ? [wakeLabel(b)] : []), ...(b.prefixes || []).map(s => "«" + s + "»"), b.classifier_hint ? "Классификатор — " + b.classifier_hint : "Классификатор выключен"];
      details.push(dialogueSummary(b.action));
      for (const [key, value] of Object.entries(b.arguments || {})) details.push((action.parameters?.[key]?.label || key) + " — " + value);
      const row = group("plugin-sample", element("strong", "", action.title + (action.effect === "write" ? " · Изменяет данные" : "")),
        element("div", "small plugin-value", details.join(" · ")));
      info.append(row);
    }
    if (m.platform) {
      const g = item.platform;
      info.append(note(g ? "Привязаны устройства — " + g.endpoints.join(", ") +
        (g.microphone ? ". Разрешён микрофон" : "") + (g.native ? ". Разрешён штатный помощник" : "") : "Нужно разрешить подключение в настройках."));
      if (item.service_key) info.append(note("Зарегистрировано устройств — " + (item.platform_devices || 0)));
    } else if (!item.bindings?.length) info.append(note("Голосовые фразы не выбраны."));
    if (m.media) {
      for (const id of ["media", "volume"]) {
        if (m.actions[id] && !item.bindings?.some(b => b.action === id)) {
          info.append(note(m.actions[id].title + " · " + dialogueSummary(id)));
        }
      }
    }
    const enabled = Object.entries(m.actions).filter(([id, spec]) => spec.tool && !item.disabled_tools?.includes(id));
    if (enabled.length) info.append(note("Инструменты модели — " + enabled.map(([, spec]) => spec.title).join(", ")));
    return info;
  }

  function manage(item) {
    const {source} = item;
    const {manifest} = source;
    const index = inventory.installed.indexOf(item);
    const op = name => button(operations[name], () => review(name, manifest.id, () => manage(item)), remove(name) ? "quiet error-text" : "");
    const controls = group("actions",
      ...(manifest.panel && item.service_key ? [openPanel(manifest)] : []),
      button("Настройки", () => configure("configure", source, undefined, item), "primary"),
      op(item.enabled ? "disable" : "enable"),
      button("Обновить", () => source.file ? localFiles(item) : resolve(source.catalog ? {catalog_id: manifest.id}
        : {update_id: manifest.id}, item)));
    const entry = catalogEntry(source);
    if (item.previous) controls.append(op("rollback"));
    if (index > 0) controls.append(op("move_up"));
    if (index < inventory.installed.length - 1) controls.append(op("move_down"));
    const info = group("plugin-stack", sourceDetails(source));
    if (item.problem) info.append(element("p", "notice error", item.problem));
    if (entry && newerVersion(entry.version, manifest.version)) info.append(element("p", "plugin-sample", "Доступно обновление до " + entry.version));
    info.append(note([item.enabled ? "Включено" : "Выключено", item.previous && "Можно вернуть версию " + item.previous.source.manifest.version].filter(Boolean).join(" · ")),
      controls, summary(item));
    if (item.enabled && !item.problem && item.bindings?.length) info.append(preview(item));
    if (item.enabled && !item.problem && item.service_key && manifest.stt && item.providers?.includes("stt")) info.append(sttTest(item));
    info.append(group("dialog-actions", op("remove"), op("purge")));
    show(manifest.name, info);
  }

  function sttTest(item) {
    const m = item.source.manifest;
    const language = element("select");
    for (const code of m.stt.languages) language.add(new Option(code, code));
    const file = element("input");
    file.type = "file";
    file.accept = "audio/*";
    const result = element("p", "plugin-value");
    result.setAttribute("role", "status");
    const run = button("Распознать запись", async () => {
      const clip = file.files[0];
      if (!clip || clip.size > 10 * 1024 * 1024) {
        result.textContent = "Выберите аудиофайл до 10 МиБ.";
        return;
      }
      file.disabled = language.disabled = run.disabled = true;
      result.textContent = "Подготовка звука…";
      try {
        const decoder = new OfflineAudioContext(1, 1, 16000);
        const buffer = await decoder.decodeAudioData(await clip.arrayBuffer());
        if (!buffer.length || buffer.length > 30 * 16000) {
          result.textContent = "Выберите запись длительностью до 30 секунд.";
          return;
        }
        const mono = new Float32Array(buffer.length);
        for (let c = 0; c < buffer.numberOfChannels; c++) {
          const data = buffer.getChannelData(c);
          for (let i = 0; i < data.length; i++) mono[i] += data[i] / buffer.numberOfChannels;
        }
        const pcm = new DataView(new ArrayBuffer(mono.length * 2));
        mono.forEach((x, i) => pcm.setInt16(i * 2, Math.max(-32768, Math.min(32767, Math.round(x * 32768))), true));
        if (!run.isConnected) return;
        result.textContent = "Распознаём…";
        const response = await request("api/plugins/recognize", {
          method: "POST", mode: "same-origin", body: pcm.buffer,
          headers: {"Content-Type": "application/octet-stream", "X-Quasar-CSRF": inventory.csrf_token,
            "X-Quasar-Plugin": m.id, "X-Quasar-Service": item.service_key, "X-Quasar-Language": language.value}
        }, 65000);
        result.textContent = response.text || "Речь не обнаружена.";
      } catch (error) {
        result.textContent = error instanceof DOMException ? "Браузер не смог прочитать запись. Попробуйте WAV." : error.message;
      } finally {
        file.disabled = language.disabled = run.disabled = false;
      }
    });
    return group("plugin-stack", element("h3", "", "Проверка распознавания"),
      note("Аудио получит расширение «" + m.name + "». Bridge только покажет текст. Команда не выполнится."),
      field("Язык записи", language), field("Аудиофайл до 30 секунд", file), run, result);
  }

  function preview(item, id) {
    const phrase = element("input");
    phrase.required = true;
    phrase.maxLength = 8000;
    const first = item.bindings?.find(b => b.wake_words?.length) || item.bindings?.find(b => b.prefixes?.length);
    const example = first?.prefixes?.[0] || item.source.manifest.actions[first?.action]?.example || "";
    phrase.value = example.replaceAll("{service_name}", () => item.settings?.service_name || "")
      .replace("{query}", "Джаз").replace(/\{music_source(?::([^{}]+))?\}/, (_, names) => "с " + (names?.split(",")[0] || item.settings?.service_name || ""));
    const word = element("input");
    word.value = first?.wake_words?.[0] || "";
    word.placeholder = "Без метки";
    word.maxLength = 80;
    const result = element("p", "notice");
    result.hidden = true;
    result.setAttribute("role", "status");
    for (const input of [phrase, word]) input.addEventListener("input", () => { result.hidden = true; });
    const test = form(() => run("Проверяем совпадение…", async () => {
      result.hidden = true;
      const probe = {text: phrase.value.trim(), wake_word: word.value.trim()};
      const decision = id ? await api("preview", {plan_id: id, ...probe}) : (await post("api/route", probe)).active;
      result.textContent = [routeName(decision.route, decision.command), decision.rule && decision.rule !== decision.command && ruleLabel(decision.rule),
        sourceNames[decision.source] || decision.source].filter(Boolean).join(" · ");
      result.hidden = false;
    }));
    test.classList.add("plugin-preview");
    const submit = element("button", "", "Проверить маршрут");
    submit.type = "submit";
    test.append(group("actions", field("Пробная фраза", phrase), field("ID слова для проверки", word), submit), note("Проверка не запускает программу и не вызывает модель."), result);
    return test;
  }

  function review(operation, id, back, fields = {}) {
    const edit = {operation, id, generation: inventory.generation, routing_revision: inventory.routing_revision, ...fields};
    const returnToEditor = () => run("Отменяем план…", async () => { await cancel(); back(); });
    run("Проверяем изменения…", async () => {
      const plan = await api("plan", edit);
      planID = plan.plan_id;
      const item = plan.installation;
      const {source} = item;
      const old = inventory.installed.find(p => p.source.manifest.id === id);
      const info = group("plugin-stack", sourceDetails(source, operation));
      if (remove(operation)) {
        info.append(element("p", "notice error", operation === "purge"
          ? "Программа, настройки и все её данные будут удалены без возможности восстановления."
          : "Программа и настройки будут удалены. Данные останутся на устройстве. Новая установка получит отдельный каталог данных."));
      } else if (operation === "disable") {
        info.append(element("p", "notice", source.manifest.service ? "Служба остановится. Файлы и настройки сохранятся." : "Фразы и выбор моделью перестанут вызывать это расширение. Настройки и данные сохранятся."));
      } else {
        if (operation === "rollback") info.append(note("Вернутся прежние настройки и фразы. Изменения в данных сохранятся."));
        if (operation === "move_up" || operation === "move_down") {
          const index = inventory.installed.indexOf(old);
          const other = index + (operation === "move_up" ? -1 : 1);
          info.append(note("Новое место в списке — " + (other + 1) + ". Поменяется местами с «" + inventory.installed[other].source.manifest.name + "»."));
        }
        if (old && ["configure", "update", "rollback"].includes(operation)) {
          const details = element("details", "raw-state");
          details.append(element("summary", "", "До изменения · " + old.source.manifest.version), sourceDetails(old.source), summary(old));
          info.append(details);
        }
        const hashes = element("details", "raw-state");
        hashes.append(element("summary", "", "Контрольные суммы SHA-256"),
          group("small", "Программа", element("code", "", source.artifact.sha256)),
          group("small", "Манифест", element("code", "", source.pin.manifest_sha256)));
        info.append(note(plan.free_bytes >= 0 ? "Свободно " + bytes(plan.free_bytes) : "Свободное место неизвестно"),
          hashes, element("h3", "", item.enabled ? "Расширение будет включено" : "Расширение будет выключено"), summary(item));
        if (item.enabled && item.bindings?.length) info.append(preview(item, planID));
      }
      for (const text of new Set(plan.warnings)) info.append(element("p", "notice", text));
      const trust = element("input");
      trust.type = "checkbox";
      const web = plan.confirmation === "web";
      if (!web && inventory.alice_enabled === false) {
        info.append(note("Для этой операции панель требует голосовой код Алисы. В текущем профиле используйте локальную команду quasar-bridge -plugin-edit с остановленным Bridge."),
          button("Назад", returnToEditor, "quiet"));
        show(operations[operation] + " · " + source.manifest.name, info);
        return;
      }
      const accept = form(() => {
        const request = {plan_id: plan.plan_id, trust: trust.checked};
        if (web) run("Применяем изменения…", () => submit("apply", request, plan));
        else challenge(plan, request, returnToEditor);
      });
      if (!remove(operation) && operation !== "disable") {
        trust.required = true;
        accept.append(risk(), field(source.catalog ? "Я доверяю этой версии и разрешаю запуск с правами Bridge"
          : "Я доверяю автору этой версии вне каталога и разрешаю запуск с правами Bridge", trust));
      }
      if (!web) accept.append(note("Для сторонней программы нужен код с колонки. Алиса произнесёт три цифры. Введите их в этой форме."));
      accept.append(actions(web ? operations[operation] : "Озвучить код", returnToEditor));
      show(operations[operation] + " · " + source.manifest.name, info, accept);
    });
  }

  function challenge(plan, request, back) {
    run("Запрашиваем код…", async () => {
      const ticket = await api("challenge", request);
      const {manifest, pin} = plan.installation.source;
      const code = element("input");
      code.id = "plugin-code";
      code.type = "text";
      code.inputMode = "numeric";
      code.pattern = "[0-9]{3}";
      code.maxLength = 3;
      code.required = true;
      code.autocomplete = "off";
      const editor = form(() => run("Подтверждаем план…", async () => {
        const value = code.value;
        code.value = "";
        await submit("confirm", {challenge_id: ticket.challenge_id, code: value}, plan);
      }));
      const help = note("Код действует " + ticket.expires_in + " с.");
      editor.append(element("strong", "", operations[plan.operation] + " · " + manifest.name + " · " + manifest.version),
        element("code", "", manifest.id + " · " + pinLabel(pin)));
      const controls = actions(operations[plan.operation], back);
      editor.append(field("Три цифры, которые произнесла Алиса", code), help, controls);
      show("Код с колонки", editor);
      expiryTimer = setTimeout(() => {
        controls.lastElementChild.disabled = true;
        help.textContent = "Код истёк. Вернитесь назад и запросите новый.";
      }, ticket.expires_in * 1000);
    });
  }

  async function submit(action, body, plan) {
    const job = await api(action, body);
    planID = "";
    if (job.status === "upload") {
      message("plugin-progress", "Передаём файл на устройство…");
      await request("api/plugins/upload", {
        method: "POST", mode: "same-origin", body: selectedFile,
        headers: {"Content-Type": "application/octet-stream", "X-Quasar-CSRF": inventory.csrf_token, "X-Quasar-Job": job.job_id}
      }, 120000);
      selectedFile = undefined;
    }
    await watch(job.job_id, plan);
  }

  async function watch(id, plan) {
    const retry = button("Проверить состояние", () => run("Проверяем состояние…", () => watch(id, plan)));
    show("Применение изменений", note("Bridge принял запрос. Можно проверить состояние операции."), retry);
    message("plugin-progress", "Применяем изменения…");
    for (let i = 0; i < 480; i++) {
      const job = await api("jobs/" + encodeURIComponent(id));
      if (job.status === "running") {
        await new Promise(resolve => setTimeout(resolve, 750));
        continue;
      }
      if (job.status === "failed") {
        show("Не удалось применить изменения", element("p", "notice error", job.error || "Проверьте журнал событий."));
        await load();
        return;
      }
      if (job.status !== "done") throw new Error("Неизвестное состояние операции.");
      installedTab = true;
      byId("plugin-search").value = "";
      const item = plan.installation;
      const content = group("plugin-stack", element("strong", "", item.source.manifest.name + " · " + item.source.manifest.version));
      if (remove(plan.operation)) content.append(note(plan.operation === "purge" ? "Расширение и данные удалены." : "Расширение удалено. Данные сохранены."));
      else {
        content.append(note(item.enabled ? "Расширение включено." : "Расширение выключено."), summary(item));
        if (item.enabled && item.bindings?.length) content.append(preview(item));
        if (item.enabled && item.source.manifest.panel) content.append(openPanel(item.source.manifest));
      }
      if (job.error) content.append(element("p", "notice error", job.error));
      const logs = element("a", "text-link", "Журнал событий");
      logs.href = "#logs";
      content.append(group("dialog-actions", logs, button("Готово", close, "primary")));
      show("Изменения применены", content);
      await load();
      return;
    }
    throw new Error("Задача ещё выполняется. Проверьте её состояние позже.");
  }

  const panels = new Map();
  let currentPanel, settingsFor;
  const panelId = m => "service-" + m.id;
  function openPanel(m) {
    return button("Открыть " + m.panel.title, () => {
      close();
      location.hash = "#" + panelId(m);
    }, "primary");
  }

  async function discoverPanels() {
    const version = loadNumber;
    try {
      const data = await api("installed");
      if (loadNumber !== version) return;
      inventory = data;
      syncPanels(data);
      const hash = location.hash.slice(1);
      if (panels.has(hash)) navigate();
      else if (!Object.hasOwn(pageNames, hash) && panels.has("service-" + hash)) location.hash = "#service-" + hash;
    } catch (_) {
      // The rest of the dashboard also works without the registry.
    }
  }

  function syncPanels(data) {
    currentPanel = undefined;
    for (const [id, view] of panels) {
      view.root.remove();
      view.link.remove();
      delete pageNames[id];
    }
    panels.clear();
    for (const item of data.installed || []) {
      const m = item.source.manifest;
      if (!item.service_key || !m.panel || !item.enabled || item.problem) continue;
      const id = panelId(m);
      const root = element("section", "service-view");
      pageNames[id] = m.panel.title;
      root.id = id;
      root.classList.add("page");
      root.hidden = true;
      root.setAttribute("aria-label", m.panel.title);
      byId("plugins").before(root);
      const link = element("a", "nav-link");
      link.href = "#" + id;
      const icon = element("span", "", "◇");
      icon.setAttribute("aria-hidden", "true");
      link.append(icon, " " + m.panel.title);
      document.querySelector('a[href="#history"].nav-link').before(link);
      panels.set(id, { item, root, link });
    }
  }

  function showPanel(page) {
    const view = panels.get(page);
    currentPanel = view;
    if (!view) return;
    const {item, root} = view;
    const {panel, actions, id} = item.source.manifest;
    const fields = element("dl", "facts");
    const controls = group("actions");
    const forms = group("plugin-stack");
    const playbackAlert = element("p", "notice error");
    playbackAlert.setAttribute("role", "alert");
    playbackAlert.hidden = true;
    const notice = element("p", "notice");
    notice.setAttribute("role", "status");
    notice.hidden = true;
    const settings = button("Настройки расширения", () => {
      settingsFor = id;
      installedTab = true;
      byId("plugin-search").value = "";
      location.hash = "#plugins";
    });
    const heading = group("section-heading", element("h3", "plugin-value", item.source.manifest.name), settings);
    root.replaceChildren(element("p", "intro", panel.description || ""), fields, playbackAlert, notice,
      group("surface plugin-stack", heading, controls, forms));
    const managed = item.source.manifest.media && item.source.manifest.playback;
    const panelFields = [...panel.fields];
    if (managed) {
      for (const [key, label] of [["playback_state", "Плеер"], ["time", "Время"]]) {
        if (!panelFields.some(f => f.key === key)) panelFields.push({key, label});
      }
    }
    const states = {buffering: "Загрузка…", playing: "Играет", paused: "На паузе", stopped: "Остановлен"};
    const values = panelFields.map(f => {
      const value = element("dd", "plugin-value", "—");
      value.dataset.field = f.key;
      fields.append(group("", element("dt", "", f.label), value));
      return value;
    });
    fields.hidden = !values.length;
    const buttons = panel.controls.map((c, index) => {
      const spec = actions[c.action];
      const inputs = new Map();
      const row = form(() => {
        invoke(index, readInputs(inputs));
      });
      if (!c.arguments) for (const [key, param] of Object.entries(spec.parameters || {})) {
        const input = parameterInput(param);
        inputs.set(key, input);
        row.append(field(param.label, input));
      }
      const btn = button(c.label || spec.title, () => inputs.size ? row.requestSubmit() : invoke(index, {}), c.action === "start" ? "primary" : "");
      if (inputs.size) {
        row.append(btn);
        row.className = "actions service-form";
        forms.append(row);
      } else {
        controls.append(btn);
      }
      return btn;
    });
    let working = false;
    let status = {};
    let commandFailed = false;
    function render() {
      const problem = status.playback_error || status.error || "";
      if (playbackAlert.textContent !== problem) playbackAlert.textContent = problem;
      playbackAlert.hidden = !problem;
      panelFields.forEach((f, index) => {
        const value = Object.hasOwn(status, f.key) ? status[f.key] : undefined;
        const mapped = f.values && Object.hasOwn(f.values, String(value)) ? f.values[value] : undefined;
        const node = values[index];
        node.parentElement.hidden = !!f.when && status[f.when] !== true;
        node.textContent = "—";
        if (node.parentElement.hidden || value == null || typeof value === "object") return;
        if (managed && f.key === "playback_state" && Object.hasOwn(states, value)) {
          node.textContent = value === "buffering" ? states.buffering : mapped ?? states[value];
        } else if (f.type === "link") {
          try {
            const url = new URL(String(value));
            if (url.protocol !== "https:" || url.username || url.password || url.port || !f.hosts.includes(url.hostname)) return;
            const link = element("a", "", url.hostname + url.pathname);
            link.href = url.href;
            link.target = "_blank";
            link.rel = "noreferrer noopener";
            node.replaceChildren(link);
          } catch { /* Ignore malformed or unapproved destinations. */ }
        } else if (f.type === "code") {
          node.replaceChildren(element("code", "", String(value)));
        } else if (f.type === "expires") {
          const expiry = new Date(Number(value) * 1000);
          if (Number.isFinite(expiry.getTime())) node.textContent = expiry > new Date() ? expiry.toLocaleTimeString() : "Срок истёк";
        } else node.textContent = mapped ?? String(value);
      });
      panel.controls.forEach((c, index) => {
        const container = buttons[index].closest("form") || buttons[index];
        container.hidden = !!c.hide_unavailable && status[c.when] !== true;
        buttons[index].disabled = working || !status.state || (c.when && status[c.when] !== true)
          || (c.action === "start" && status.state !== "stopped") || (c.action === "stop" && status.state === "stopped");
      });
    }
    async function invoke(control, args) {
      if (working || currentPanel !== view || !fields.isConnected) return;
      if (control !== undefined && buttons[control].disabled) return;
      working = true;
      if (control !== undefined) {
        commandFailed = false;
        notice.textContent = "Выполняется…";
        notice.classList.remove("error");
        notice.hidden = false;
      }
      render();
      try {
        const res = await api("service", {id, service_key: item.service_key, control, arguments: args});
        status = res.status;
        if (control !== undefined || status.playback_error || status.error || (!commandFailed && notice.classList.contains("error"))) {
          notice.textContent = control !== undefined && !status.playback_error && !status.error ? res.message : "";
          notice.classList.remove("error");
          notice.hidden = !notice.textContent;
        }
      } catch (error) {
        commandFailed = control !== undefined;
        notice.textContent = error.message;
        notice.hidden = false;
        notice.classList.add("error");
      } finally {
        working = false;
        view.nextRefresh = performance.now() + (managed && ["buffering", "playing"].includes(status.playback_state) ? 750 : 3500);
        render();
      }
    }
    view.nextRefresh = 0;
    view.refresh = () => invoke();
    view.refresh();
  }

  window.setInterval(() => {
    if (!document.hidden && currentPanel && performance.now() >= currentPanel.nextRefresh) currentPanel.refresh();
  }, 1000);


  function setup() {
    byId("plugin-voice").addEventListener("click", voiceSettings);
    byId("plugin-files").addEventListener("click", () => localFiles());
    byId("plugin-add").addEventListener("click", () => github());
    byId("plugin-refresh").addEventListener("click", () => load(!installedTab));
    byId("plugin-search").addEventListener("input", render);
    for (const id of ["plugin-installed", "plugin-catalog"]) {
      byId(id).addEventListener("click", () => {
        installedTab = id === "plugin-installed";
        byId("plugin-search").value = "";
        render();
        if (!installedTab && catalog?.refresh_due && !byId("plugin-refresh").disabled) load();
      });
    }
    byId("plugin-close").addEventListener("click", close);
    byId("plugin-dialog").addEventListener("cancel", event => { event.preventDefault(); close(); });
  }

  function summaryText() {
    if (!inventory) return "—";
    const installed = inventory.installed || [];
    return installed.length ? "Включено " + installed.filter(i => i.enabled && !i.problem).length + " из " + installed.length : "Нет установленных";
  }

  return {setup, close, load, showCommands, discoverPanels, showPanel, summaryText};
})();
