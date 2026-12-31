// Run with "node plugins.mjs" after npm ci. All requests are handled locally.
// No Bridge, network access, speaker or real executable is needed for this test.
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { chromium } from "playwright";
import { pluginsRoot } from "./plugins-root.mjs";

const assets = new URL("../../cmd/quasar-bridge/", import.meta.url);
const manifest = JSON.parse(await readFile(new URL("template/sh/plugin.json", pluginsRoot)));
const ytMusic = JSON.parse(await readFile(new URL("yt-music/plugin.base.json", pluginsRoot)));
// This fixture exercises a 1.0.0 → 1.1.0 upgrade regardless of the bundled version.
manifest.version = "1.0.0";
manifest.context = true;
manifest.actions.hello.dialogue = "append";
manifest.actions.bye.dialogue = "reset";
manifest.settings = {
  token: {type:"secret", label:"Ключ сервиса"},
  constructor: {type:"string", label:"Метка", default:"Без метки"},
  enabled: {type:"boolean", label:"Показывать имя", default:true},
  who: {type:"string", label:"Имя", default:"Гость"},
  count: {type:"integer", label:"Повторов", default:2},
  mode: {type:"choice", label:"Стиль", options:["Коротко", "Подробно"], default:"Коротко"}
};
manifest.summary = '<img src="x" onerror="alert(1)">';
manifest.actions.hello.classifier_hint = "Поздороваться по просьбе пользователя";
const source = {manifest, target:"linux-sh", artifact:manifest.artifacts["linux-sh"], catalog:true,
  pin:{repository:"builtin/bridge-hello", tag:"v1.0.0", manifest_sha256:"a".repeat(64)}};
const catalog = {entries:[{...manifest, repository:source.pin.repository, targets:["linux-sh"], review:"Сборка проверена", pr:77}], status:"Встроенный пример"};
const inventory = {wake_words:{"джарвис":true, "дом":false}, csrf_token:"session", uid:0, installed:[], generation:1, routing_revision:"v1", free_bytes:1048576};
let lastEdit, plan, challenge, applied, confirmed, polls = 0, cancels = 0;
const collection = "acme/collection";
const base = "https://github.com/" + collection;
const commit = "b".repeat(40);
let selected, updated, refreshes = 0;
let speaker;
const browser = await chromium.launch();
try {
  const page = await browser.newPage({viewport:{width:375, height:720}, colorScheme:"dark"});
  const errors = [];
  page.on("pageerror", error => errors.push(error));
  page.setDefaultTimeout(4500);
  await page.route("**/*", async route => {
    const req = route.request();
    const file = new URL(req.url()).pathname.slice("/diagnostics/".length);
    if (!file || /\.(css|js)$/.test(file)) {
      const name = !file ? "diagnostics.html" : file.startsWith("app.") ? file.replace("app.", "diagnostics.") : "diagnostics_" + file;
      return route.fulfill({path:new URL(name, assets).pathname});
    }
    const body = req.postDataJSON();
    if (req.method() === "POST") assert.equal(req.headers()["x-quasar-csrf"], inventory.csrf_token);
    const reply = json => route.fulfill({json});
    switch (file) {
      case "api/status": return reply({});
      case "api/config": return reply({settings:[]});
      case "api/plugins/installed": return reply(inventory);
      case "api/plugins/service":
        assert.equal(body.id, "test-player");
        return reply({status: speaker});
      case "api/plugins/catalog": return reply({...catalog, refresh_due: refreshes === 0});
      case "api/plugins/refresh": {
        refreshes++;
        return reply({...catalog, entries: [...catalog.entries, {...ytMusic, repository: collection, targets:["linux-arm64"]}]});
      }
      case "api/plugins/resolve":
        if (body.repository === collection) {
          const choices = ["counter", "bridge-hello"].map(id => body.tree
            ? {label: "plugins/" + id, url: base + "/tree/" + commit + "/plugins/" + id}
            : {label: id + "-v1.0.0", url: base + "/releases/tag/" + id + "-v1.0.0"});
          return reply({choices});
        }
        if (body.repository?.startsWith(base + "/") || body.update_id) {
          if (body.update_id) updated = body;
          else selected = body.repository;
          const pin = {repository:collection, repository_id:7, owner_id:8,
            ...(selected.includes("/tree/") ? {commit, path:"plugins/bridge-hello"} : {tag:"bridge-hello-v1.0.0"})};
          return reply({source:{...source, catalog:false, pin}, source_id:"selected"});
        }
        source.catalog = Boolean(body.catalog_id);
        source.pin.repository = body.repository || "builtin/bridge-hello";
        return reply({source, source_id:"source"});
      case "api/plugins/plan":
        assert.equal(body.routing_revision, inventory.routing_revision);
        assert.equal(body.generation, inventory.generation);
        lastEdit = structuredClone(body);
        const secret_set = {token: body.settings?.token === undefined ? Boolean(inventory.installed[0]?.secret_set?.token) : !!body.settings.token};
        if (body.settings) delete body.settings.token;
        plan = {plan_id:"plan", confirmation:source.catalog ? "web" : "voice", operation:body.operation, installation:{source, enabled:true,
          bindings:body.bindings, settings:body.settings, secret_set, context:body.context,
          dialogue_overrides:body.dialogue_overrides, append_actions:body.append_actions}, free_bytes:inventory.free_bytes, warnings:[]};
        return reply(plan);
      case "api/plugins/preview":
        assert.equal(body.plan_id, plan.plan_id);
        assert.equal(body.wake_word, "джарвис");
        return reply({route:"command", command:"p.bridge-hello.hello", source:"rule"});
      case "api/plugins/challenge":
        challenge = body;
        assert.equal(plan.confirmation, "voice");
        return reply({challenge_id:"ticket", expires_in:90});
      case "api/plugins/apply":
        assert.equal(plan.confirmation, "web");
        applied = body;
        return reply({job_id:"job"});
      case "api/plugins/cancel":
        cancels++;
        return reply({status:"cancelled"});
      case "api/plugins/confirm":
        confirmed = body;
        assert.deepEqual(body, {challenge_id:"ticket", code:"123"});
        return reply({job_id:"job"});
      case "api/plugins/jobs/job":
        if (!polls++) return reply({status:"running"});
        inventory.installed = [structuredClone(plan.installation)];
        catalog.entries[0].version = "1.1.0";
        source.manifest.version = "1.1.0";
        source.manifest.actions.next = {title:"Новое действие", prefixes:["новая фраза"], effect:"write", example:"Новая фраза"};
        return reply({status:"done"});
      default: throw Error("Unexpected request " + file);
    }
  });
  const click = name => page.getByRole("button", {name, exact:true}).click();
  const dialog = page.getByRole("dialog");
  const fits = async () => assert.ok(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth + 1));
  await page.goto("http://localhost:18443/diagnostics/#plugins");
  await page.getByText(/Сборка проверена .* PR №77/).waitFor();
  const youtube = page.locator("#plugin-cards article").filter({hasText: ytMusic.name});
  await youtube.getByRole("button", {name:"Подробнее"}).waitFor();
  assert.equal(refreshes, 1);
  assert.equal(await page.locator("#plugin-cards article").count(), 2);
  assert.equal(await page.getByRole("link", {name:"AirPlay", exact:true}).count(), 0);
  await page.locator("#plugin-search").fill("bridge-hello");
  for (const tree of [false, true]) {
    await click("Добавить из GitHub");
    await dialog.getByLabel("Публичный репозиторий").fill(collection);
    if (tree) await dialog.getByLabel("Если версия не указана").selectOption("tree");
    await click("Разобрать ссылку");
    const picker = dialog.getByLabel(tree ? "Папка расширения" : "Выпуск расширения");
    await picker.selectOption({index:1});
    await fits();
    await click("Проверить расширение");
    await dialog.getByText(/Сторонняя программа/).waitFor();
    assert.equal(selected, base + (tree ? "/tree/" + commit + "/plugins/bridge-hello" : "/releases/tag/bridge-hello-v1.0.0"));
    await dialog.getByText(tree ? /plugins\/bridge-hello/ : /bridge-hello-v1\.0\.0/).waitFor();
    await fits();
    await click("Назад");
    assert.equal(await picker.inputValue(), selected);
    await click("Назад");
    assert.equal(await dialog.getByLabel("Публичный репозиторий").inputValue(), collection);
    await click("Закрыть");
  }
  await click("Добавить из GitHub");
  await dialog.getByLabel("Публичный репозиторий").fill("builtin/bridge-hello");
  await click("Разобрать ссылку");
  await dialog.getByText(/Сторонняя программа/).waitFor();
  await dialog.getByText("Напрямую из GitHub").waitFor();
  const instructions = dialog.locator(".plugin-instructions");
  assert.equal(await instructions.count(), 0);
  await click("Проверить перед установкой");
  await click("Озвучить код");
  assert.equal(challenge, undefined);
  await dialog.getByLabel(/Я доверяю автору/).check();
  await click("Озвучить код");
  await dialog.getByLabel(/Три цифры/).waitFor();
  assert.deepEqual(challenge, {trust:true, plan_id:"plan"});
  assert.equal(await dialog.getByText(/терминал|SSH|plugin-approval/).count(), 0);
  await fits();
  await click("Закрыть");
  manifest.install_instructions = ytMusic.install_instructions + "\nhttps://github.com/SPAWNRYS-ban/ytm-alice";
  const checkInstructions = async () => {
    const text = instructions.locator(".plugin-value");
    await text.waitFor();
    assert.equal(await text.textContent(), manifest.install_instructions);
    assert.match(await text.innerText(), /ytm-alice/);
    const link = instructions.getByRole("link");
    assert.equal(await link.getAttribute("href"), "https://github.com/SPAWNRYS-ban/ytm-alice");
    assert.equal(await link.getAttribute("rel"), "noopener noreferrer");
    await fits();
  };
  await click("Подробнее");
  await checkInstructions();
  await dialog.getByLabel("Имя", {exact:true}).fill("Алиса");
  await dialog.getByLabel("Показывать имя").uncheck();
  await dialog.getByLabel("Ключ сервиса", {exact:true}).fill("test-config-secret");
  await dialog.getByLabel(/Передавать контекст/).check();
  await dialog.getByLabel("Стиль").selectOption("Подробно");
  await dialog.getByLabel("Повторов").fill("3");
  await dialog.getByLabel(/Разрешить выбор моделью/).first().check();
  const rule = dialog.locator(".plugin-rule").filter({has: page.locator("select")}).nth(1);
  const mode = rule.getByLabel("Условие вызова");
  const dialogue = rule.getByLabel("Диалог после команды");
  const consent = rule.getByLabel("Разрешить добавление в контекст модели");
  assert.equal(await dialogue.inputValue(), "");
  assert.ok(await consent.isHidden());
  assert.ok(!await dialog.getByLabel("Разрешить добавление в контекст модели").first().isChecked());
  await dialogue.selectOption("append");
  assert.ok(!await consent.isChecked());
  await consent.check();
  await dialogue.selectOption("preserve");
  assert.ok(await consent.isHidden());
  await dialogue.selectOption("");
  assert.ok(await rule.getByText(/забудет текущую тему/).isVisible());
  await dialogue.selectOption("append");
  await mode.selectOption("wake");
  assert.ok(await rule.getByLabel(/Начало фразы/).isHidden());
  assert.ok(await rule.getByLabel(/Разрешить выбор моделью/).isDisabled());
  assert.ok(await rule.getByLabel(/Разрешить выбор моделью/).isHidden());
  const ids = rule.getByLabel(/ID слов активации/);
  await ids.fill("  ");
  assert.ok(await ids.evaluate(el => !el.validity.valid));
  await click("+ джарвис");
  assert.equal(await ids.inputValue(), "джарвис");
  await mode.selectOption("both");
  assert.ok(await rule.getByLabel(/Начало фразы/).isVisible());
  await fits();
  await click("Ниже — Поздороваться");
  await fits();
  await click("Проверить перед установкой");
  await dialog.getByRole("button", {name:"Проверить маршрут"}).waitFor();
  await checkInstructions();
  await click("Проверить маршрут");
  await dialog.getByText(/p.bridge-hello.hello/).waitFor();
  assert.equal(cancels, 1);
  assert.deepEqual(lastEdit.dialogue_overrides, {bye:"append"});
  assert.deepEqual(lastEdit.append_actions, ["bye"]);
  await dialog.getByText(/добавление не разрешено/).waitFor();
  await dialog.getByText(/Добавить фразу и ответ .*ваш выбор/).waitFor();
  assert.equal(lastEdit.settings.token, "test-config-secret");
  assert.equal(lastEdit.context, true);
  assert.ok(!(await dialog.innerText()).includes("test-config-secret"));
  await dialog.getByText(/Ключ сервиса — задано/).waitFor();
  assert.equal(plan.installation.bindings[0].action, "bye");
  assert.deepEqual(plan.installation.bindings[0].wake_words, ["джарвис"]);
  assert.deepEqual(plan.installation.bindings[0].prefixes, manifest.actions.bye.prefixes);
  assert.ok(!Object.hasOwn(plan.installation.bindings[1], "wake_words"));
  assert.equal(plan.installation.bindings[1].classifier_hint, manifest.actions.hello.classifier_hint);
  assert.deepEqual(plan.installation.settings, {constructor:"Без метки", enabled:false, who:"Алиса", count:3, mode:"Подробно"});
  assert.equal(await dialog.locator("img").count(), 0);
  await dialog.getByText(/Без изоляции · root/).waitFor();
  await fits();
  assert.equal(await dialog.getByRole("button", {name:/код/i}).count(), 0);
  await dialog.getByText("Контрольные суммы SHA-256").click();
  await dialog.getByText(source.pin.manifest_sha256).waitFor();
  await fits();
  await click("Установить");
  assert.equal(applied, undefined);
  await dialog.getByLabel(/Я доверяю этой версии/).check();
  await click("Установить");
  await click("Готово");
  assert.deepEqual(applied, {trust:true, plan_id:"plan"});
  assert.equal(confirmed, undefined);
  await page.getByText("Доступно обновление 1.0.0 → 1.1.0").waitFor();
  await click("Управление");
  await instructions.locator("summary").click();
  await checkInstructions();
  manifest.install_instructions = '<img src=x onerror=alert(1)>\njavascript:alert(1)\nhttps://user@example.org/docs\nhttp://example.org/';
  await click("Обновить");
  assert.equal(await dialog.getByLabel("Новое действие", {exact:true}).isChecked(), false);
  const firstAction = dialog.locator(".plugin-rule").first();
  assert.equal(await firstAction.getByLabel("Диалог после команды").inputValue(), "append");
  assert.ok(await firstAction.getByLabel("Разрешить добавление в контекст модели").isChecked());
  await firstAction.getByLabel("Диалог после команды").selectOption("");
  assert.equal(await dialog.getByLabel("Метка").inputValue(), "Без метки");
  await fits();
  assert.equal(await instructions.locator(".plugin-value").innerText(), manifest.install_instructions);
  assert.equal(await instructions.locator("img,a").count(), 0);
  await click("Проверить перед обновлением");
  await dialog.getByLabel(/Я доверяю этой версии/).waitFor();
  assert.equal(plan.operation, "update");
  assert.deepEqual(lastEdit.dialogue_overrides, {});
  assert.deepEqual(lastEdit.append_actions, []);
  assert.ok(!Object.hasOwn(lastEdit.settings, "token"));
  assert.equal(lastEdit.context, true);
  assert.equal(await instructions.first().locator(".plugin-value").innerText(), manifest.install_instructions);
  assert.deepEqual(plan.installation.bindings, inventory.installed[0].bindings);
  assert.deepEqual(plan.installation.settings, inventory.installed[0].settings);
  await click("Закрыть");
  await click("Управление");
  await click("Настройки");
  await dialog.getByRole("button", {name:"Проверить изменения"}).waitFor();
  await fits();
  assert.equal(await dialog.getByLabel("Ключ сервиса", {exact:true}).inputValue(), "");
  await dialog.getByLabel(/Удалить сохранённое значение/).check();
  await click("Проверить изменения");
  await dialog.getByRole("button", {name:"Сохранить настройки"}).waitFor();
  assert.equal(lastEdit.settings.token, "");
  assert.equal(plan.operation, "configure");
  await click("Закрыть");
  await click("Управление");
  await click("Удалить с данными");
  await dialog.getByText(/без возможности восстановления/).waitFor();
  await click("Закрыть");
  inventory.installed[0].source.catalog = false;
  inventory.installed[0].source.pin = {repository:collection, repository_id:7, owner_id:8, commit, path:"plugins/bridge-hello"};
  await click("Обновить список");
  await page.locator("#plugin-cards").getByText(collection, {exact:true}).waitFor();
  await click("Управление");
  await click("Обновить");
  await dialog.getByText(/Обновление с версии/).waitFor();
  assert.deepEqual(updated, {update_id:"bridge-hello"});
  await click("Закрыть");
  await click("Добавить из GitHub");
  await dialog.getByLabel("Публичный репозиторий").fill(collection + "-demo");
  await click("Разобрать ссылку");
  await click("Проверить перед установкой");
  await dialog.getByLabel(/Я доверяю автору/).check();
  await click("Озвучить код");
  await dialog.getByLabel(/Три цифры/).fill("123");
  await click("Установить");
  await click("Готово");
  assert.deepEqual(confirmed, {challenge_id:"ticket", code:"123"});
  // A catalog installation can already route named requests before its
  // manifest gains a dedicated setting. Preserve both aliases on upgrade.
  const old = inventory.installed[0];
  old.source.manifest.media = true;
  const greeting = old.bindings.find(b => b.action === "hello");
  greeting.prefixes = [...old.source.manifest.actions.hello.prefixes, "включи {query} {music_source:Маяк,Канал}"];
  await page.reload();
  await click("Управление");
  await click("Настройки");
  const names = dialog.getByLabel(/Название сервиса в конце команды/);
  assert.equal(await names.inputValue(), "Маяк,Канал");
  await names.fill("Радио, Эфир");
  await click("Проверить изменения");
  await dialog.getByRole("button", {name:"Озвучить код"}).waitFor();
  const modified = lastEdit.bindings.find(b => b.action === "hello");
  assert.equal(modified.prefixes.at(-1), "включи {query} {music_source:Радио,Эфир}");
  assert.ok(!Object.hasOwn(lastEdit.settings, "service_name"));
  await click("Закрыть");
  source.manifest.version = "1.2.0";
  source.manifest.media = true;
  source.manifest.settings.service_name = {type:"string", label:"Имя для музыки", default:"Новое"};
  source.manifest.settings.service_aliases = {type:"string", label:"Варианты имени", default:""};
  source.manifest.actions.hello.prefixes = ["включи {query} {music_source}"];
  await click("Управление");
  await click("Обновить");
  assert.equal(await dialog.getByLabel("Имя для музыки").inputValue(), "Маяк");
  assert.equal(await dialog.getByLabel("Варианты имени").inputValue(), "Канал");
  await click("Проверить перед обновлением");
  await dialog.getByRole("button", {name:"Озвучить код"}).waitFor();
  assert.deepEqual(lastEdit.bindings.find(b => b.action === "hello").prefixes, source.manifest.actions.hello.prefixes);
  await click("Закрыть");
  // A previously installed plugin need not know the new buffering label.
  const player = { ...manifest, id: "test-player", name: "Test player", service: "stdio",
    media: true, playback: true, panel: { title: "Test player", controls: [],
      fields: [{key:"playback_state", label:"Плеер", values:{playing:"Играет"}}] }};
  inventory.installed = [{source:{...source, manifest:player}, enabled:true, service_key:"test"}];
  speaker = {state:"running", playback_state:"buffering", time:"0:05 / 2:10"};
  await page.goto("http://localhost/diagnostics/#service-test-player");
  await page.reload();
  const service = page.locator("#service-test-player");
  const state = service.locator('[data-field="playback_state"]');
  await state.getByText("Загрузка…", {exact:true}).waitFor();
  assert.equal(await service.locator('[data-field="time"]').innerText(), "0:05 / 2:10");
  speaker.playback_error = "Колонка не подтвердила запуск <img src=x>";
  const warning = service.getByRole("alert");
  await warning.waitFor();
  assert.equal(await warning.innerText(), speaker.playback_error);
  assert.equal(await warning.locator("img").count(), 0);
  speaker = {state:"running", playback_state:"playing", time:"0:06 / 2:10"};
  await state.getByText("Играет", {exact:true}).waitFor();
  assert.equal(await warning.count(), 0);
  assert.equal(await service.locator('[data-field="time"]').innerText(), "0:06 / 2:10");
  assert.deepEqual(errors, []);
  console.log("Extensions panel checks passed");
} finally {
  await browser.close();
}
