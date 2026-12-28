import { execFileSync } from "node:child_process";
import { pathToFileURL } from "node:url";

// Use exactly the fixtures shipped with the module pinned in go.mod.
const dir = execFileSync("go", ["list", "-f", "{{.Dir}}", "github.com/skrashevich/quasar-bridge-plugins/plugins"],
  {cwd: new URL("../../", import.meta.url), encoding: "utf8"}).trim();
export const examplesRoot = pathToFileURL(dir + "/");
