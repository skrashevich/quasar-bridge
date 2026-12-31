#!/usr/bin/env node
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { readFile, mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import { fileURLToPath } from "node:url";
import { tmpdir } from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { chromium } from "playwright";
import { pluginsRoot } from "./plugins-root.mjs";
import { declineAccountLogin } from "./account.mjs";

const HOST = "127.0.0.1";
const MODEL = "demo-model";
const FIRST = "Спроси нейросеть: почему небо голубое?";
const SECOND = "А что меняется на закате?";
const ANSWERS = [
  "Молекулы воздуха сильнее рассеивают синий свет, чем красный. Поэтому рассеянный солнечный свет со всех сторон неба кажется голубым.",
  "На закате свет проходит через более толстый слой воздуха. Синий свет сильнее рассеивается по пути, а до нас доходит больше красного и оранжевого света.",
];

async function listen(server) {
  server.listen(0, HOST);
  await once(server, "listening");
  return server.address().port;
}

async function unusedPort() {
  const probe = createServer();
  const port = await listen(probe);
  await new Promise((resolve, reject) => probe.close(error => error ? reject(error) : resolve()));
  return port;
}

async function checkTheme(page, output) {
  const picker = page.getByRole("combobox", { name: "Тема", exact: true });
  const expectScheme = scheme => page.waitForFunction(expected => getComputedStyle(document.documentElement).colorScheme === expected, scheme);
  assert.equal(await picker.inputValue(), "system");
  await page.emulateMedia({ colorScheme: "dark" });
  await expectScheme("dark");
  await page.screenshot({ path: path.join(output, "web-panel-overview-dark.png"), animations: "disabled" });

  await picker.selectOption("light");
  await page.reload();
  await expectScheme("light");
  assert.equal(await picker.inputValue(), "light");
  await picker.selectOption("system");
  await expectScheme("dark");
  await page.emulateMedia({ colorScheme: "light" });
  await expectScheme("light");
  await picker.selectOption("dark");
  await expectScheme("dark");
}

async function checkRouting(page, output) {
  await page.getByRole("link", { name: "Маршрутизация", exact: true }).click();
  await page.getByRole("button", { name: "Добавить правило" }).click();
  const editor = page.getByRole("dialog");
  const preview = editor.getByRole("form", { name: "Проверить это правило" });
  const phrase = preview.getByLabel("Пробная фраза");
  const wake = preview.getByLabel("ID слова активации");
  const result = preview.getByRole("status");
  const revision = async () => (await (await page.request.get(new URL("api/routing", page.url()).href)).json()).saved_revision;
  const initialRevision = await revision();
  await editor.getByLabel("Обработчик").selectOption("home");
  await editor.getByLabel("Содержит любую из фраз").fill("свет");
  await editor.locator("#rule-extra summary").click();
  await editor.getByLabel("ID слов активации").fill("demo");
  await editor.getByRole("button", { name: "Добавить группу" }).click();
  await editor.getByLabel("Любая фраза из группы").fill("мастерской");
  await phrase.fill("Включи свет в мастерской");
  await phrase.press("Enter");
  await result.filter({ hasText: "Фраза не подходит" }).waitFor();
  await wake.fill("demo");
  assert.ok(await result.isHidden());
  await preview.getByRole("button", { name: "Проверить" }).click();
  await result.filter({ hasText: "Условия совпали. Обработчик — Умный дом." }).waitFor();
  assert.equal(await revision(), initialRevision);
  await editor.getByLabel("Название").fill("Свет в мастерской");
  await editor.getByRole("button", { name: "Сохранить и применить" }).click();
  await editor.waitFor({ state: "hidden" });
  const test = page.locator("#routing-test");
  await test.getByLabel("Пробная фраза").fill("Включи свет в мастерской");
  await test.getByLabel("ID слова активации").fill("demo");
  const check = async expected => {
    const response = page.waitForResponse(r => r.url().endsWith("/api/route"));
    await test.getByRole("button", { name: "Проверить", exact: true }).click();
    const result = await (await response).json();
    assert.equal(result.active.rule, expected);
    assert.deepEqual(result.active, result.saved);
    assert.equal(result.classifier_called, false);
    await page.locator("#routing-result").waitFor();
  };
  await test.getByLabel("ID слова активации").fill("another");
  await check("home_devices");
  await test.getByLabel("ID слова активации").fill("demo");
  await check("Свет в мастерской");
  await page.screenshot({ path: path.join(output, "web-panel-routing.png"), animations: "disabled" });
  await page.locator("#routing-live summary").click();
  await page.getByRole("button", { name: "Определить маршрут" }).click();
  await page.locator("#routing-live-result").filter({ hasText: "Алиса · Home Assistant отключён · Свет в мастерской" }).waitFor();
  await page.getByRole("button", { name: "Изменить правило Свет в мастерской" }).click();
  assert.equal(await phrase.inputValue(), "");
  assert.ok(await result.isHidden());
  const savedRevision = await revision();
  await editor.locator("#rule-extra summary").click();
  await phrase.fill("Включи свет в мастерской");
  await wake.fill("demo");
  await preview.getByRole("button", { name: "Проверить" }).click();
  await result.filter({ hasText: "Условия совпали. Обработчик — Умный дом." }).waitFor();
  const viewport = page.viewportSize();
  await page.setViewportSize({ width: viewport.width, height: 1200 });
  assert.ok(await editor.evaluate(dialog => dialog.scrollHeight <= dialog.clientHeight + 1), "rule editor screenshot would crop the preview or actions");
  await editor.screenshot({ path: path.join(output, "web-panel-rule-editor.png"), animations: "disabled" });
  await page.setViewportSize(viewport);
  await editor.locator("#rule-extra summary").click();
  await editor.getByLabel("Правило включено").uncheck();
  await editor.getByLabel("Содержит любую из фраз").fill("вентилятор");
  await phrase.fill("Включи свет в мастерской");
  await wake.fill("demo");
  await wake.press("Enter");
  await result.filter({ hasText: "Фраза не подходит" }).waitFor();
  await editor.getByLabel("Содержит любую из фраз").fill("свет");
  await editor.getByLabel("Регулярное выражение Go").fill("[");
  await phrase.press("Enter");
  await result.filter({ hasText: "Проверьте синтаксис" }).waitFor();
  await editor.getByLabel("Регулярное выражение Go").fill("");
  await phrase.press("Enter");
  await result.filter({ hasText: "Условия совпали" }).filter({ hasText: "Правило выключено" }).waitFor();
  assert.equal(await revision(), savedRevision);
  await editor.getByRole("button", { name: "Сохранить и применить" }).click();
  await editor.waitFor({ state: "hidden" });
  await check("home_devices");
  await page.getByRole("button", { name: "Изменить правило Свет в мастерской" }).click();
  await editor.getByLabel("Правило включено").check();
  await editor.getByLabel("Место в списке").selectOption("");
  await editor.getByRole("button", { name: "Сохранить и применить" }).click();
  await editor.waitFor({ state: "hidden" });
  await check("home_devices");
  await page.getByRole("button", { name: "Изменить правило Свет в мастерской" }).click();
  page.once("dialog", dialog => dialog.accept());
  await editor.getByRole("button", { name: "Удалить правило…" }).click();
  await editor.waitFor({ state: "hidden" });
  await page.getByRole("button", { name: "Изменить правило Свет в мастерской" }).waitFor({ state: "detached" });
}

async function captureCommandEditor(page, output) {
  await page.getByRole("button", { name: "Добавить команду" }).click();
  const dialog = page.locator("#command-dialog");
  await dialog.getByLabel("ID команды").fill("voice_note");
  await dialog.getByLabel("Тайм-аут").fill("5");
  await dialog.getByLabel("Путь к программе").fill("/data/opt/quasar-bridge/commands/voice-note");
  await dialog.getByRole("button", { name: "Добавить аргумент" }).click();
  await dialog.getByLabel("Аргумент программы").fill("/data/opt/quasar-bridge/notes.jsonl");
  await dialog.getByLabel("Когда выбирать эту команду").fill("Сохранить голосовую заметку в блокнот");
  await dialog.getByRole("heading").click();
  await dialog.screenshot({ path: path.join(output, "web-panel-command-editor.png"), animations: "disabled" });
  const viewport = page.viewportSize();
  await page.setViewportSize({ width: 390, height: 844 });
  assert.ok(await dialog.evaluate(d => d.scrollWidth <= d.clientWidth + 1), "mobile command editor overflow");
  const requestCode = dialog.getByRole("button", { name: "Получить код", exact: true });
  await requestCode.scrollIntoViewIfNeeded();
  const notice = await dialog.locator("#command-code-notice").boundingBox();
  const button = await requestCode.boundingBox();
  assert.ok(notice && button && notice.y >= 0 && notice.y + notice.height <= button.y && button.y + button.height <= 844, "readable code notice above the mobile action");
  // This off-device screenshot has no aliced; KUYASE exercises the native RPC.
  const commandURL = "**/api/routing/command";
  await page.route(commandURL, route => {
    const edit = route.request().postDataJSON();
    assert.equal(edit.action, "create");
    assert.equal(edit.id, "voice_note");
    return route.fulfill({ status: 202, json: { status: "confirmation_required", challenge_id: "demo-screenshot", expires_in: 90 } });
  }, { times: 1 });
  await requestCode.click();
  const code = dialog.getByLabel("Код с колонки", { exact: true });
  await code.waitFor();
  assert.equal(await code.inputValue(), "");
  assert.ok(await dialog.evaluate(d => d.scrollWidth <= d.clientWidth + 1), "mobile confirmation overflow");
  await dialog.screenshot({ path: path.join(output, "web-panel-command-confirm.png"), animations: "disabled" });
  await dialog.getByRole("button", { name: "Закрыть редактор команды" }).click();
  await page.setViewportSize(viewport);
}

async function checkPlugins(page, output, binary, config) {
  const click = name => page.getByRole("button", { name, exact: true }).click();
  const dialog = page.locator("#plugin-dialog");
  const cli = (...args) => execFileSync(binary, ["-config", config, ...args], {encoding:"utf8", stdio:["ignore", "pipe", "pipe"]});
  const approve = async (operation, trust) => {
    if (trust) await dialog.getByRole("checkbox", {name: /Я доверяю/}).check();
    assert.equal(await dialog.getByRole("button", {name: /код/i}).count(), 0);
    await dialog.getByRole("button", {name: operation, exact: true}).click();
    await click("Готово");
  };
  await page.getByRole("link", {name: "Расширения", exact:true}).click();
  assert.equal(await page.getByRole("link", {name: "AirPlay", exact:true}).count(), 0);
  const cards = page.locator("#plugin-cards article");
  await cards.filter({hasText: "builtin/counter"}).waitFor();
  await cards.filter({hasText: "builtin/station-status"}).waitFor();
  const details = id => cards.filter({hasText: "builtin/" + id}).getByRole("button", {name: "Подробнее"}).click();
  const viewport = page.viewportSize();
  await page.setViewportSize({width: 1560, height: 920});
  await page.locator("#plugin-cards").screenshot({path: path.join(output, "web-panel-plugin-catalog.png"), animations: "disabled"});
  await page.setViewportSize(viewport);
  await details("bridge-hello");
  const hello = dialog.locator(".plugin-rule").filter({hasText:"Поздороваться"});
  const dialogue = hello.getByLabel("Диалог после команды");
  const allow = hello.getByLabel("Разрешить добавление в контекст модели");
  await dialogue.selectOption("append");
  assert.equal(await allow.isChecked(), false);
  await allow.check();
  await hello.screenshot({path: path.join(output, "web-panel-plugin-dialogue.png"), animations: "disabled"});
  await click("Проверить перед установкой");
  await dialog.getByText(/Добавить фразу и ответ .*ваш выбор/).waitFor();
  await click("Проверить маршрут");
  await dialog.getByText(/Вызов команды.*p\.bridge-hello\./).waitFor();
  await page.setViewportSize({width: 1040, height: 1570});
  await dialog.screenshot({path: path.join(output, "web-panel-plugin-plan.png"), animations: "disabled"});
  await page.setViewportSize(viewport);
  await approve("Установить", true);
  await click("Управление");
  await click("Выключить");
  await approve("Выключить", false);
  await click("Управление");
  await click("Включить");
  await approve("Включить", true);
  await click("Управление");
  await dialog.getByRole("button", {name:"Настройки",exact:true}).click();
  assert.equal(await dialogue.inputValue(), "append");
  assert.ok(await allow.isChecked());
  await dialogue.selectOption("reset");
  assert.ok(await allow.isHidden());
  await click("Проверить изменения");
  await dialog.getByText(/Завершить диалог .*ваш выбор/).waitFor();
  await approve("Сохранить настройки", true);
  const result = JSON.parse(cli("-query", "Поздоровайся со мной"));
  assert.equal(result.Route, "command");
  assert.equal(result.Answer, "Привет! Рад тебя слышать.");
  await click("Управление");
  await click("Удалить с данными");
  await approve("Удалить с данными", false);

  for (const [id, queries] of [
    ["counter", [["Плюс один на счётчике", "На счётчике 1."], ["Сколько на счётчике", "На счётчике 1."]]],
    ["station-status", [["Сколько места на колонке", "В разделе данных свободно"]]],
  ]) {
    await page.locator("#plugin-catalog").click();
    await details(id);
    await click("Проверить перед установкой");
    await approve("Установить", true);
    for (const [phrase, answer] of queries) {
      const response = JSON.parse(cli("-query", phrase));
      assert.equal(response.Route, "command");
      assert.ok(response.Answer.startsWith(answer), response.Answer);
    }
    await click("Управление");
    await click("Удалить с данными");
    await approve("Удалить с данными", false);
  }

  // Local desktop approval and raw file upload with the real Go server.
  if (process.getuid?.() !== 0) {
    await click("Установить из файлов");
    const files = ["plugin.json", "hello.sh"].map(name =>
      fileURLToPath(new URL("template/sh/" + name, pluginsRoot)));
    await dialog.locator("input[type=file]").setInputFiles(files);
    await click("Проверить расширение");
    await click("Проверить перед установкой");
    await approve("Установить", true);
    assert.equal(JSON.parse(cli("-query", "Поздоровайся со мной")).Route, "command");
    await click("Управление");
    await click("Удалить с данными");
    await approve("Удалить с данными", false);

    await click("Установить из файлов");
    const stopwatch = ["plugin.json", "stopwatch.sh"].map(name =>
      fileURLToPath(new URL("examples/stopwatch/" + name, pluginsRoot)));
    await dialog.locator("input[type=file]").setInputFiles(stopwatch);
    await click("Проверить расширение");
    await dialog.getByRole("heading", {name:"Инструменты модели"}).waitFor();
    await click("Проверить перед установкой");
    await approve("Установить", true);
    const link = page.getByRole("link", {name:"Секундомер", exact:true});
    await link.click();
    const panel = page.locator("#service-stopwatch");
    await panel.locator('[data-field="state"]').filter({hasText:"Остановлен"}).waitFor();
    await panel.getByRole("button", {name:"Запустить"}).click();
    await panel.locator('[data-field="state"]').filter({hasText:"Идёт отсчёт"}).waitFor();
    await panel.getByRole("button", {name:"Отметить круг"}).click();
    await panel.locator('[data-field="laps"]').filter({hasText:"1"}).waitFor();
    await page.reload();
    await panel.locator('[data-field="laps"]').filter({hasText:"1"}).waitFor();
    await page.screenshot({path:path.join(output,"web-panel-stopwatch.png"), animations:"disabled"});
    await panel.getByRole("button", {name:"Настройки расширения"}).click();
    const start = dialog.locator(".plugin-rule").filter({hasText:"запусти секундомер"});
    await start.getByLabel(/Точные фразы|Начало фразы/).fill("начни отсчёт");
    const condition = start.getByLabel("Условие вызова");
    await condition.selectOption("both");
    await start.getByLabel(/ID слов активации/).fill("джарвис");
    await start.screenshot({path:path.join(output,"web-panel-plugin-wakeword.png"), animations:"disabled"});
    await condition.selectOption("phrase");
    await dialog.getByRole("checkbox", {name:"Сбросить", exact:true}).last().uncheck();
    await click("Проверить изменения");
    await approve("Сохранить настройки", true);
    assert.equal(JSON.parse(cli("-route", "начни отсчёт")).command, "p.stopwatch.start");
    assert.notEqual(JSON.parse(cli("-route", "запусти секундомер")).command, "p.stopwatch.start");
    await click("Управление");
    await click("Выключить");
    await approve("Выключить", false);
    await link.waitFor({state:"detached"});
    await click("Управление");
    await click("Удалить с данными");
    await approve("Удалить с данными", false);

    // Test an explicitly granted recognizer via the real host and PCM pipe.
    const stt = JSON.parse(await readFile(stopwatch[0]));
    stt.id = "test-speech";
    stt.name = "Проверка STT";
    delete stt.panel;
    stt.actions = Object.fromEntries(["start", "status", "stop"].map(k => [k, stt.actions[k]]));
    stt.providers = ["stt"];
    stt.stt = {languages:["ru","en"], format:"s16le", sample_rate:16000, channels:1};
    const recognizer = Buffer.from(`#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"stt.push"'*)
      test "$QUASAR_PLUGIN_STT_FD" = 3 || exit 1
      test "$(dd bs=1 count=3200 <&3 2>/dev/null | wc -c)" -eq 3200 || exit 1 ;;
    *'"method":"stt.finish"'*)
      echo '{"status":{"state":"running"},"recognition":{"text":"Тестовая запись","final":true}}'; continue ;;
  esac
  echo '{"status":{"state":"running"}}'
done
`);
    stt.artifacts = {"linux-sh":{file:"test.sh", size:recognizer.length, sha256:createHash("sha256").update(recognizer).digest("hex")}};
    await click("Установить из файлов");
    await dialog.locator("input[type=file]").setInputFiles([
      {name:"plugin.json", mimeType:"application/json", buffer:Buffer.from(JSON.stringify(stt))},
      {name:"test.sh", mimeType:"text/plain", buffer:recognizer}
    ]);
    await click("Проверить расширение");
    const grant = dialog.getByLabel(/^Распознавание речи/);
    assert.equal(await grant.isChecked(), false);
    await grant.check();
    await click("Проверить перед установкой");
    await approve("Установить", true);
    await click("Управление");
    // 100 ms of 16 kHz mono PCM silence with a WAV header.
    const wav = Buffer.alloc(3244);
    wav.write("RIFF"); wav.writeUInt32LE(3236, 4); wav.write("WAVEfmt ", 8);
    wav.writeUInt32LE(16, 16); wav.writeUInt16LE(1, 20); wav.writeUInt16LE(1, 22);
    wav.writeUInt32LE(16000, 24); wav.writeUInt32LE(32000, 28);
    wav.writeUInt16LE(2, 32); wav.writeUInt16LE(16, 34); wav.write("data", 36); wav.writeUInt32LE(3200, 40);
    await dialog.getByLabel("Аудиофайл до 30 секунд").setInputFiles({name:"test.wav", mimeType:"audio/wav",buffer:wav});
    await click("Распознать запись");
    await dialog.getByText("Тестовая запись", {exact:true}).waitFor();
    await click("Закрыть");
    await click("Распознавание речи");
    const mode = dialog.getByLabel("По умолчанию");
    assert.equal(await mode.inputValue(), "yandex");
    await mode.selectOption("local");
    await click("Добавить правило");
    await dialog.getByLabel("Слово активации или ID источника").fill("lab");
    await dialog.getByLabel(/^Режим/).selectOption("offline");
    await click("Сохранить настройки");
    await click("Готово");
    await click("Распознавание речи");
    assert.equal(await mode.inputValue(), "local");
    assert.equal(await dialog.getByLabel(/^Режим/).inputValue(), "offline");
    await click("Удалить правило");
    await mode.selectOption("yandex");
    await click("Сохранить настройки");
    await click("Готово");
    await click("Управление");
    await click("Удалить с данными");
    await approve("Удалить с данными", false);


    // Exercise the real service binaries on the desktop host via a sh launcher.
    async function uploadService(id) {
      const source = new URL(id + "/", pluginsRoot);
      const manifest = JSON.parse(await readFile(new URL("plugin.base.json", source)));
      const executable = path.join(path.dirname(config), id);
      execFileSync("go", ["build", "-o", executable, "github.com/skrashevich/quasar-bridge-plugins/plugins/" + id]);
      const launcher = Buffer.from("#!/bin/sh\nexec '" + executable.replaceAll("'", "'\\''") + "'\n");
      manifest.artifacts = {"linux-sh":{file:"launch.sh", size:launcher.length, sha256:createHash("sha256").update(launcher).digest("hex")}};
      await click("Установить из файлов");
      await dialog.locator("input[type=file]").setInputFiles([
        {name:"plugin.json", mimeType:"application/json", buffer:Buffer.from(JSON.stringify(manifest))},
        {name:"launch.sh", mimeType:"text/plain", buffer:launcher}
      ]);
      await click("Проверить расширение");
    }

    await uploadService("soundcloud");
    const tokenField = dialog.getByLabel("Токен личной веб-сессии SoundCloud", {exact:true});
    assert.equal(await tokenField.getAttribute("type"), "password");
    await click("Проверить перед установкой");
    await approve("Установить", true);
    await page.getByRole("link", {name:"SoundCloud", exact:true}).click();
    const sc = page.locator("#service-soundcloud");
    await sc.locator('[data-field="account"]').filter({hasText:"Публичный доступ"}).waitFor();
    assert.equal(await sc.getByRole("button", {name:"Пауза", exact:true}).isDisabled(), true);
    await page.screenshot({path:path.join(output,"web-panel-soundcloud.png"), animations:"disabled"});
    // Offline: neither operation may contact a real service without a speaker/account.
    await sc.getByLabel("Трек, исполнитель, плейлист или ссылка").fill("Джаз");
    await sc.getByRole("button", {name:"Включить", exact:true}).click();
    await sc.getByText(/нужна одна подключённая колонка/).waitFor();
    await sc.getByRole("button", {name:"Мои плейлисты", exact:true}).click();
    await sc.getByText(/укажите действующий токен/).waitFor();
    await page.getByRole("link", {name:"Расширения", exact:true}).click();
    await click("Управление");
    await click("Удалить с данными");
    await approve("Удалить с данными", false);
    const commands = [];
    const state = {status:"stopped", index:0, queue:[]};
    const ytm = createServer(async (req, res) => {
      if (req.url === "/api/command" && req.method === "POST") {
        const chunks = [];
        for await (const chunk of req) chunks.push(chunk);
        const cmd = JSON.parse(Buffer.concat(chunks));
        if (cmd.action.startsWith("auth-tv-")) {
          const waiting = cmd.action !== "auth-tv-cancel";
          res.end(JSON.stringify({tv_login: waiting ? {
            status:"waiting", user_code:"DEMO-1234", verification_url:"https://www.youtube.com/activate",
            expires_at:Math.floor(Date.now()/1000)+300
          } : {status:"idle"}}));
          return;
        }
        commands.push(cmd);
        if (cmd.action === "play") {
          state.queue = [{title:cmd.query}, {title:"Летний вечер"}];
          state.status = "playing";
        } else if (cmd.action === "pause") state.status = "paused";
      }
      res.end(JSON.stringify({state}));
    });
    try {
      const port = await listen(ytm);
      await uploadService("yt-music");
      assert.equal(await dialog.getByLabel("Запускать вместе с Bridge").isChecked(), true);
      await dialog.getByLabel("Порт локальной панели ytm-alice").fill(String(port));
      await dialog.getByLabel(/Передавать контекст/).check();
      await click("Проверить перед установкой");
      await approve("Установить", true);
      await page.getByRole("link", {name:"YouTube Music", exact:true}).click();
      const music = page.locator("#service-yt-music");
      await music.locator('[data-field="state"]').filter({hasText:"Работает"}).waitFor();
      await music.getByRole("button", {name:"Войти по коду"}).click();
      await music.getByText("DEMO-1234").waitFor();
      assert.equal(await music.locator('[data-field="activation"] a').getAttribute("href"), "https://www.youtube.com/activate");
      await music.getByRole("button", {name:"Отменить вход"}).click();
      await music.locator('[data-field="code"]').waitFor({state:"hidden"});
      await music.getByLabel("Исполнитель или трек").fill("Вечерний джаз");
      await music.getByRole("button", {name:"Найти и включить"}).click();
      await music.locator('[data-field="track"]').filter({hasText:"Вечерний джаз"}).waitFor();
      await music.locator('[data-field="up_next"]').filter({hasText:"Летний вечер"}).waitFor();
      await music.getByRole("button", {name:"Пауза"}).click();
      await music.locator('[data-field="player"]').filter({hasText:"Пауза"}).waitFor();
      await page.screenshot({path:path.join(output,"web-panel-yt-music.png"), animations:"disabled"});
      await music.getByRole("button", {name:"Отключить службу"}).click();
      await music.locator('[data-field="state"]').filter({hasText:"Остановлена"}).waitFor();
      assert.deepEqual(commands, [{action:"play", query:"Вечерний джаз"}, {action:"pause"}]);
      await page.getByRole("link", {name:"Расширения", exact:true}).click();
      await click("Управление");
      await click("Удалить с данными");
      await approve("Удалить с данными", false);
    } finally {
      ytm.close();
    }

    // Exercise the real AirPlay manifest without opening a receiver on the test host.
    const manifest = JSON.parse(await readFile(new URL("airplay/plugin.base.json", pluginsRoot)));
    const program = Buffer.from(`#!/bin/sh
while IFS= read -r input; do
  case "$input" in
    *'"method":"stop"'*) echo '{"status":{"state":"stopped"}}'; exit 0;;
    *) echo '{"status":{"state":"running","name":"Demo","connected":true,"playing":false,"volume_db":-18}}';;
  esac
done
`);
    manifest.artifacts = {"linux-sh":{file:"demo.sh", size:program.length, sha256:createHash("sha256").update(program).digest("hex")}};
    await click("Установить из файлов");
    await dialog.locator("input[type=file]").setInputFiles([
      {name:"plugin.json", mimeType:"application/json", buffer:Buffer.from(JSON.stringify(manifest))},
      {name:"demo.sh", mimeType:"text/plain", buffer:program}
    ]);
    await click("Проверить расширение");
    await click("Проверить перед установкой");
    await approve("Установить", true);
    await page.getByRole("link", {name:"AirPlay", exact:true}).click();
    const player = page.locator("#service-airplay");
    await player.getByRole("button", {name:"Включить AirPlay"}).click();
    await player.locator('[data-field="connected"]').filter({hasText:/^Подключён$/}).waitFor();
    await player.getByLabel("Громкость, %").fill("40");
    await player.getByRole("button", {name:"Установить громкость"}).click();
    await player.getByRole("button", {name:"Пауза"}).click();
    await player.getByRole("button", {name:"Настройки расширения"}).click();
    const voice = dialog.locator(".plugin-rule").filter({hasText:"включи эйрплей"}).getByLabel(/Точные фразы|Начало фразы/);
    await voice.fill("включи приёмник");
    await dialog.getByRole("heading", {name:"Действия и фразы"}).scrollIntoViewIfNeeded();
    await dialog.screenshot({path:path.join(output,"web-panel-airplay-phrases.png"), animations:"disabled"});
    await click("Проверить изменения");
    await approve("Сохранить настройки", true);
    assert.equal(JSON.parse(cli("-route", "включи приёмник")).command, "p.airplay.start");
    assert.notEqual(JSON.parse(cli("-route", "включи эйрплей")).command, "p.airplay.start");
    await click("Управление");
    await click("Удалить с данными");
    await approve("Удалить с данными", false);
  }
}

async function checkAccount(page, output) {
  await page.getByRole("link", { name: "ChatGPT", exact: true }).click();
  await page.getByText("Вход не выполнен", { exact: true }).waitFor();
  await declineAccountLogin(page);
  assert.equal(await page.locator("html").evaluate(root => getComputedStyle(root).colorScheme), "dark");
  await page.getByRole("link", { name: "Вернуться в панель" }).click();
  await page.getByText("Вход не выполнен", { exact: true }).waitFor();

  // Present a second loopback Host to simulate a panel opened by a remote
  // browser. The real API selects the manual return and validates its state.
  await page.route("**/api/chatgpt/start", async route => {
    const forwarded = new URL(route.request().url());
    forwarded.hostname = "127.0.0.2";
    const response = await route.fetch({ headers: { ...route.request().headers(), host: forwarded.host, origin: forwarded.origin } });
    await route.fulfill({ response });
  });
  await page.getByRole("button", { name: "Войти через ChatGPT" }).click();
  const accountLink = page.getByRole("link", { name: "Открыть ChatGPT в новой вкладке" });
  await accountLink.waitFor();
  const authorization = new URL(await accountLink.getAttribute("href"));
  const callback = new URL(authorization.searchParams.get("redirect_uri"));
  assert.equal(callback.port, "1455");
  assert.equal(await page.getByLabel("Адрес после входа").inputValue(), "");
  await page.locator("#account .account-surface").first().screenshot({ path: path.join(output, "web-panel-chatgpt-login.png"), animations: "disabled" });
  callback.search = new URLSearchParams({ state: authorization.searchParams.get("state"), error: "access_denied" });
  await page.getByLabel("Адрес после входа").fill(callback.href);
  await page.getByRole("button", { name: "Завершить вход" }).click();
  await page.locator("#account-message").filter({ hasText: "Вход отменён" }).waitFor();
  assert.equal(await page.getByLabel("Адрес после входа").inputValue(), "");
}

async function checkModelPicker(page, output) {
  let current = MODEL;
  let loads = 0;
  let models = [];
  const subscriptionStatus = async route => {
    const response = await route.fetch();
    const status = await response.json();
    await route.fulfill({ response, json: { ...status, llm_api: "chatgpt", llm_model: current } });
  };
  await page.route("**/diagnostics/api/status", subscriptionStatus);
  await page.route("**/api/chatgpt", route => route.fulfill({ json: { signed_in: true, uses_chatgpt: true, email: "demo@example.invalid" } }));
  await page.route("**/api/chatgpt/models", route => {
    if (route.request().method() === "POST") {
      assert.deepEqual(route.request().postDataJSON(), {});
      loads++;
      if (loads === 2) return route.fulfill({ status: 502, json: { error: "Каталог временно недоступен" } });
      models = [{ id: "demo-fast", name: "Быстрая модель" }];
      if (loads > 2) models.push({ id: "demo-reasoning", name: "Модель рассуждений" });
    } else {
      assert.equal(route.request().method(), "GET");
    }
    return route.fulfill({ json: { models, active: current, saved: current, writable: true } });
  });
  await page.route("**/api/chatgpt/model", route => {
    assert.deepEqual(route.request().postDataJSON(), { model: "demo-reasoning", expected_model: current });
    current = "demo-reasoning";
    return route.fulfill({ json: { active: current, saved: current, writable: true } });
  });
  await page.reload();
  const picker = page.getByRole("combobox", { name: "Модель подписки ChatGPT" });
  await page.getByText("Нажмите «Обновить список», чтобы получить модели ChatGPT.").waitFor();
  assert.equal(loads, 0);
  assert.ok(await picker.isDisabled());
  const refresh = page.getByRole("button", { name: "Обновить список" });
  await refresh.click();
  await picker.getByRole("option", { name: "Быстрая модель (demo-fast)" }).waitFor({ state: "attached" });
  assert.equal(await picker.inputValue(), "");
  const apply = page.getByRole("button", { name: "Применить модель" });
  assert.ok(await apply.isDisabled());
  await refresh.click();
  await page.getByText("Каталог временно недоступен").waitFor();
  assert.ok(await picker.isDisabled());
  await refresh.click();
  await picker.selectOption("demo-reasoning");
  await page.locator("#account-provider").filter({ hasText: "Bridge использует ChatGPT. Выбранная модель — " + MODEL }).waitFor();
  assert.ok(await apply.isEnabled());
  await page.locator("#account").screenshot({ path: path.join(output, "web-panel-chatgpt-model.png"), animations: "disabled" });
  await apply.click();
  await page.getByText("Для следующих запросов выбрана модель demo-reasoning.").waitFor();
  assert.ok(await apply.isDisabled());
  await page.getByRole("button", { name: "Обновить", exact: true }).click();
  await picker.getByRole("option", { name: "Модель рассуждений (demo-reasoning)" }).waitFor({ state: "attached" });
  assert.equal(await picker.inputValue(), "demo-reasoning");
  assert.equal(loads, 3);
  await page.unroute("**/diagnostics/api/status", subscriptionStatus);
}

async function seedHistory(file) {
  const events = [];
  function turn(time, query, route, answer, end = "response") {
    const fields = { time, session: "demo-speaker", request: String(events.length), route };
    events.push({ ...fields, event: "request", text: query });
    if (answer || end === "response") events.push({ ...fields, event: end === "cancel" ? "progress" : "response", text: answer, delivered: true });
    if (end === "cancel") events.push({ ...fields, event: "cancel" });
  }
  turn("2026-11-20T18:20:00Z", "Как выглядит длинная ссылка?", "llm", "https://example.com/" + "abcdef".repeat(90));
  turn("2026-11-20T18:32:00Z", "Расскажи про спутники", "llm", "У Земли один естественный спутник.", "cancel");
  turn("2026-11-20T18:35:00Z", "А у Марса?", "llm", "", "unfinished");
  turn("2026-11-20T18:36:00Z", "Стоп", "yandex", "");
  turn("2026-11-21T09:12:00Z", "Что взять в поход?", "llm", "Для короткой прогулки пригодятся:\n• Вода и лёгкий перекус\n• Дождевик\n• Заряженный телефон");
  turn("2026-11-21T09:14:00Z", "Добавь дождевик в список покупок", "yandex", "Добавила дождевик в список покупок.");
  turn("2026-11-21T09:15:00Z", "Что теперь в списке?", "yandex", "В списке покупок один пункт — дождевик.");
  await writeFile(file, events.map(event => JSON.stringify(event)).join("\n") + "\n", { mode: 0o600 });
}

async function checkHistory(page, output) {
  await page.getByRole("link", { name: "История", exact: true }).click();
  const thread = page.getByRole("region", { name: "Реплики по времени" });
  const turns = thread.locator(".history-turn");
  await thread.getByText("Что теперь в списке?", { exact: true }).waitFor();
  assert.equal(await turns.count(), 7);
  assert.equal(await thread.locator(".history-date").count(), 2);
  assert.equal(await turns.first().locator(".from-user .chat-text").textContent(), "Как выглядит длинная ссылка?");
  assert.equal(await turns.nth(1).locator(".from-assistant .chat-text").textContent(), "У Земли один естественный спутник.");
  assert.deepEqual(await thread.locator(".history-note").allTextContents(), ["Запрос прерван", "Нейросеть · Запись неполная", "Алиса · Текст ответа не записан"]);
  assert.equal(await turns.nth(2).locator(".from-assistant").count(), 0);
  assert.equal(await turns.nth(3).locator(".from-assistant").count(), 0);
  assert.ok(await thread.evaluate(el => el.scrollHeight - el.clientHeight - el.scrollTop < 2));

  const search = page.getByRole("searchbox", { name: "Поиск по тексту" });
  await search.fill("дождевик");
  await search.press("Enter");
  await page.locator("#history-summary").filter({ hasText: "3 запроса" }).waitFor();
  assert.match(await turns.first().locator(".from-assistant .chat-text").textContent(), /\n• Вода/);
  const user = await turns.last().locator(".from-user").boundingBox();
  const reply = await turns.last().locator(".from-assistant").boundingBox();
  assert.ok(user.x > reply.x && user.y < reply.y);
  await page.getByRole("heading", { name: "Разговоры с колонкой" }).click();
  await page.screenshot({ path: path.join(output, "web-panel-history.png"), animations: "disabled" });
  await search.fill("несуществующаяфраза");
  await search.press("Enter");
  await thread.getByText("Записей не найдено.", { exact: false }).waitFor();
  await search.fill("");
  const until = page.getByLabel("По дату");
  await until.fill("2026-11-20");
  await page.getByRole("button", { name: "Найти", exact: true }).click();
  await page.locator("#history-summary").filter({ hasText: "4 запроса" }).waitFor();
  assert.equal(await thread.locator(".history-date").count(), 1);
  await until.fill("");
}

async function capture(binary, output) {
  const temp = await mkdtemp(path.join(tmpdir(), "quasar-web-screenshots-"));
  const conversations = [];
  let backendError;
  let bridge;
  let browser;
  const backend = createServer(async (request, response) => {
    try {
      assert.equal(request.method, "POST");
      assert.equal(request.url, "/v1/chat/completions");
      const chunks = [];
      for await (const chunk of request) chunks.push(chunk);
      const { model, messages } = JSON.parse(Buffer.concat(chunks).toString("utf8"));
      assert.equal(model, MODEL);
      const prompts = messages.filter(message => message.role === "user").map(message => message.content);
      const turn = conversations.length;
      assert.match(prompts[0], /почему небо голубое\?/i);
      assert.equal(prompts.length, turn + 1);
      if (turn === 1) assert.equal(prompts[1], SECOND);
      assert.ok(ANSWERS[turn], "unexpected extra model request");
      conversations.push(prompts);
      response.writeHead(200, { "Content-Type": "application/json" });
      response.end(JSON.stringify({
        id: `demo-${turn + 1}`, object: "chat.completion", model: MODEL,
        choices: [{ index: 0, message: { role: "assistant", content: ANSWERS[turn] }, finish_reason: "stop" }],
      }));
    } catch (error) {
      backendError = error;
      response.writeHead(400).end();
    }
  });

  try {
    const mockPort = await listen(backend);
    const bridgePort = await unusedPort();
    let panelPort = await unusedPort();
    while (panelPort === bridgePort) panelPort = await unusedPort();
    const config = path.join(temp, "config.json");
    const speakerConfig = path.join(temp, "quasar.cfg");
    await writeFile(speakerConfig, JSON.stringify({ common: { deviceType: "yandexmidi", softwareVersion: "1.2.3.4" } }));
    const credentials = path.join(temp, "account.json");
    const journal = path.join(temp, "conversations.jsonl");
    await seedHistory(journal);
    await writeFile(config, JSON.stringify({
      listen: `${HOST}:${bridgePort}`,
      upstream: `ws://${HOST}:${mockPort}/uni.ws`,
      mode: "hybrid",
      diagnostics: { port: panelPort, network_access: false },
      llm_base_url: `http://${HOST}:${mockPort}/v1`,
      llm_model: MODEL,
      airplay: { disabled: false },
      assistant_tools: { enabled: false },
      conversation_log: { enabled: true, path: journal },
      routing: { default_route: "llm" },
    }), { mode: 0o600 });
    bridge = spawn(binary, ["-config", config, "-speaker-config", speakerConfig], { cwd: temp, env: { ...process.env, QUASAR_LLM_CHATGPT_AUTH_FILE: credentials, QUASAR_PLUGIN_CATALOG_URL: '' }, stdio: ["ignore", "inherit", "inherit"] });
    const spawned = once(bridge, "spawn");
    await spawned;

    const url = `http://${HOST}:${panelPort}/diagnostics/`;
    let ready = false;
    for (let attempt = 0; attempt < 50; attempt++) {
      assert.equal(bridge.exitCode, null, "Bridge exited before serving its diagnostics");
      const result = await fetch(url + "api/status", { signal: AbortSignal.timeout(1000) }).catch(() => undefined);
      if (result?.ok && (await result.json()).status === "ok") {
        ready = true;
        break;
      }
      await delay(100);
    }
    assert.ok(ready, "Bridge diagnostics did not become ready");

    await mkdir(output, { recursive: true });
    browser = await chromium.launch({ headless: true });
    const page = await browser.newPage({ viewport: { width: 1040, height: 925 }, deviceScaleFactor: 1, locale: "ru-RU", timezoneId: "UTC" });
    const pageErrors = [];
    page.on("pageerror", error => pageErrors.push(error.message));
    // The demo runs off-device. Use a fictitious bootloader serial in public screenshots.
    await page.route("**/diagnostics/api/status", async route => {
      const status = await route.fetch();
      const data = await status.json();
      data.speaker.serial_number = "DEMO0000000001";
      await route.fulfill({ response: status, json: data });
    });
    await page.goto(url);
    await page.locator("#station-model").filter({ hasText: "Яндекс Станция 2" }).waitFor();
    assert.equal(await page.locator("#station-serial").textContent(), "DEMO0000000001");
    assert.equal(await page.locator("#station-firmware").textContent(), "1.2.3.4");
    await page.locator("#overview-model").filter({ hasText: MODEL }).waitFor();
    await page.screenshot({ path: path.join(output, "web-panel-overview.png"), animations: "disabled" });

    await checkTheme(page, output);
    await checkHistory(page, output);
    await page.getByRole("link", { name: "Настройки", exact: true }).click();
    await page.locator("#config-summary").filter({ hasText: /Доступно настроек: [1-9]/ }).waitFor();
    await page.getByRole("link", { name: "Редактор правил маршрутизации" }).waitFor();
    await page.screenshot({ path: path.join(output, "web-panel-settings.png"), animations: "disabled" });
    await checkRouting(page, output);
    await captureCommandEditor(page, output);
    await checkPlugins(page, output, binary, config);
    await checkAccount(page, output);
    await checkModelPicker(page, output);
    await page.setViewportSize({ width: 390, height: 844 });
    for (const section of ["overview", "routing", "plugins", "account", "history"]) {
      await page.goto(url + "#" + section);
      await page.locator("#" + section).waitFor();
      if (section === "history") {
        await page.locator("#history-summary").filter({ hasText: "7 запросов" }).waitFor();
        assert.ok(await page.locator("#history-items").evaluate(el => el.scrollWidth <= el.clientWidth));
        const filters = page.getByRole("button", { name: "Поиск и фильтры" });
        assert.ok(await page.locator("#history-form").isHidden());
        await filters.click();
        assert.ok(await page.getByRole("searchbox").isVisible());
        await filters.click();
        assert.equal(await filters.getAttribute("aria-expanded"), "false");
        const picker = page.getByRole("combobox", { name: "Тема", exact: true });
        await picker.selectOption("light");
        await page.screenshot({ path: path.join(output, "web-panel-history-mobile.png"), fullPage: true, animations: "disabled" });
        await picker.selectOption("dark");
      }
      assert.equal(await page.getByRole("combobox", { name: "Тема", exact: true }).inputValue(), "dark");
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), section + " exceeds mobile width");
    }
    await page.getByRole("combobox", { name: "Тема", exact: true }).selectOption("system");
    await page.setViewportSize({ width: 1040, height: 1150 });
    await page.getByRole("link", { name: "Чат", exact: true }).click();
    const input = page.getByRole("textbox", { name: "Сообщение" });
    for (const [index, prompt] of [FIRST, SECOND].entries()) {
      await input.fill(prompt);
      const received = page.waitForResponse(response => response.url() === url + "api/query");
      await input.press("Enter");
      const response = await received;
      if (backendError) throw backendError;
      assert.ok(response.ok(), `query returned HTTP ${response.status()}`);
      assert.equal((await response.json()).route, "llm");
      await page.getByText(ANSWERS[index], { exact: true }).waitFor();
    }
    assert.equal(conversations.length, 2);
    const messages = page.locator("#chat-messages .chat-message");
    assert.equal(await messages.count(), 4);
    await page.getByRole("heading", { name: "Чат", exact: true }).click();
    const insideViewport = await messages.evaluateAll(items => {
      const viewport = document.querySelector("#chat-scroll").getBoundingClientRect();
      return items.every(item => {
        const bounds = item.getBoundingClientRect();
        return bounds.top >= viewport.top && bounds.bottom <= viewport.bottom;
      });
    });
    assert.ok(insideViewport, "capture would crop a chat message");
    await page.mouse.move(5, 5);
    await page.screenshot({ path: path.join(output, "web-panel-chat.png"), animations: "disabled" });
    assert.deepEqual(pageErrors, []);
  } finally {
    await browser?.close();
    if (bridge?.pid && bridge.exitCode === null && bridge.signalCode === null) {
      const exited = once(bridge, "exit");
      bridge.kill();
      await exited;
    }
    backend.closeAllConnections();
    await new Promise(resolve => backend.close(resolve));
    await rm(temp, { recursive: true, force: true });
  }
}

const [, , binary, output] = process.argv;
if (!binary || !output || process.argv.length !== 4) {
  console.error("Usage: node capture.mjs <quasar-bridge-binary> <output-directory>");
  process.exitCode = 2;
} else {
  await capture(path.resolve(binary), path.resolve(output));
}
