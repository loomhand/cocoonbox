//! Script-tool plugins an image installs as JSON files in one directory, each run by its own program.

use std::path::{Path, PathBuf};

use serde::Deserialize;
use serde_json::Value;

use crate::config::Automation;
use crate::tools;

const MAX_DESCRIPTION: usize = 2048;

/// A file the plugin serves over MCP.
#[derive(Deserialize)]
pub struct Resource {
    pub uri: String,
    pub path: PathBuf,
    pub mime: String,
    pub description: String,
}

/// One plugin tool.
#[derive(Deserialize)]
pub struct Plugin {
    pub name: String,
    pub description: String,
    /// The program that runs the tool's scripts in place of Node.
    pub bin: PathBuf,
    #[serde(default)]
    pub resources: Vec<Resource>,
}

impl Plugin {
    fn check(&self) -> Result<(), String> {
        let name_ok = self.name.ends_with("_run")
            && self.name.starts_with(|c: char| c.is_ascii_lowercase())
            && self
                .name
                .chars()
                .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '_');
        if !name_ok {
            return Err(format!("name {:?} is not ^[a-z][a-z0-9_]*_run$", self.name));
        }
        let builtin = tools::main_tools(true, Automation::Desk)
            .into_iter()
            .chain(tools::remote_tools(Automation::Desk))
            .any(|t| t.name == self.name.as_str());
        if builtin {
            return Err(format!("name {} is a built-in tool", self.name));
        }
        if self.description.chars().count() > MAX_DESCRIPTION {
            return Err(format!("description over {MAX_DESCRIPTION} characters"));
        }
        if !self.bin.is_absolute() {
            return Err(format!("bin {} is not absolute", self.bin.display()));
        }
        Ok(())
    }
}

/// Reads the valid `*.json` script-tool plugins in `dir` in file-name order, skipping service specs and logging each rejected file.
pub fn load(dir: &Path) -> Vec<Plugin> {
    let mut plugins: Vec<Plugin> = Vec::new();
    for file in sorted_files(dir, "json") {
        let raw = std::fs::read(&file)
            .map_err(|e| e.to_string())
            .and_then(|raw| serde_json::from_slice::<Value>(&raw).map_err(|e| e.to_string()));
        if raw.as_ref().is_ok_and(|v| v.get("service").is_some()) {
            continue;
        }
        let plugin = raw
            .and_then(|v| serde_json::from_value::<Plugin>(v).map_err(|e| e.to_string()))
            .and_then(|p| p.check().map(|()| p))
            .and_then(|p| {
                if plugins.iter().any(|q| q.name == p.name) {
                    Err(format!("name {} is taken", p.name))
                } else {
                    Ok(p)
                }
            });
        match plugin {
            Ok(p) => plugins.push(p),
            Err(e) => eprintln!("plugins: skip {}: {e}", file.display()),
        }
    }
    plugins
}

pub(crate) fn sorted_files(dir: &Path, ext: &str) -> Vec<PathBuf> {
    let Ok(entries) = std::fs::read_dir(dir) else {
        return Vec::new();
    };
    let mut files: Vec<PathBuf> = entries
        .flatten()
        .map(|e| e.path())
        .filter(|p| p.extension().is_some_and(|x| x == ext))
        .collect();
    files.sort();
    files
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    fn write(dir: &Path, file: &str, body: &str) {
        std::fs::write(dir.join(file), body).unwrap();
    }

    #[test]
    fn loads_valid_plugins_in_file_name_order_and_skips_the_rest() {
        let dir = tempfile::tempdir().unwrap();
        let d = dir.path();
        let bin = |name: &str| d.join("bin").join(name);
        let guide = d.join("a").join("GUIDE.md");
        let plugin = |name: &str, description: &str, bin: &Path| {
            json!({"name": name, "description": description, "bin": bin}).to_string()
        };
        write(d, "20-b.json", &plugin("beta_run", "b", &bin("b")));
        write(
            d,
            "10-a.json",
            &json!({"name": "alpha_run", "description": "a", "bin": bin("a"), "resources": [{"uri": "cocoonbox://a/GUIDE.md", "path": guide, "mime": "text/markdown", "description": "g"}]}).to_string(),
        );
        write(d, "30-badname.json", &plugin("Gamma", "c", &bin("c")));
        write(d, "31-builtin.json", &plugin("script_run", "c", &bin("c")));
        write(
            d,
            "32-relative.json",
            &plugin("rel_run", "c", Path::new("bin/c")),
        );
        write(d, "33-dup.json", &plugin("alpha_run", "c", &bin("c")));
        write(
            d,
            "34-long.json",
            &plugin("long_run", &"x".repeat(MAX_DESCRIPTION + 1), &bin("c")),
        );
        write(d, "35-broken.json", "{");
        write(
            d,
            "36-service.json",
            &json!({"service": "cocoonbox", "bin": bin("cocoonbox-agent"), "args": ["toolhost"], "tools": []}).to_string(),
        );
        write(d, "40-c.txt", &plugin("text_run", "c", &bin("c")));
        let got = load(d);
        let names: Vec<&str> = got.iter().map(|p| p.name.as_str()).collect();
        assert_eq!(names, ["alpha_run", "beta_run"]);
        assert_eq!(got[0].resources[0].path, guide);
        assert!(got[1].resources.is_empty());
    }

    #[test]
    fn the_toolhost_service_spec_lists_every_toolhost_tool_serve_sends_and_none_on_mcp() {
        let path =
            Path::new(env!("CARGO_MANIFEST_DIR")).join("../image/desk/service/cocoonbox.json");
        let spec: serde_json::Value =
            serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap();
        let names: Vec<&str> = spec["tools"]
            .as_array()
            .unwrap()
            .iter()
            .map(|t| t["name"].as_str().unwrap())
            .collect();
        for n in &names {
            assert!(
                !n.ends_with("_run")
                    && !["desk_", "model_", "safety_"]
                        .iter()
                        .any(|p| n.starts_with(p))
                    && ![
                        "gui_plan",
                        "script_run",
                        "desk",
                        "screenshot",
                        "status",
                        "usage",
                    ]
                    .contains(n),
                "{n} collides with shuttle"
            );
        }
        let shuttle = [
            "desk",
            "gui_plan",
            "script_run",
            "screenshot",
            "agent_usage",
        ];
        let sent = tools::remote_tools(Automation::Desk)
            .into_iter()
            .chain(tools::computer_tools(Automation::Desk))
            .map(|t| t.name.into_owned())
            .filter(|n| !shuttle.contains(&n.as_str()));
        let internal = [
            "computer_screenshot",
            "computer_end",
            "gui_flows",
            "run_screenshot",
            "shell_close",
            "browser_end",
            "browser_close",
            "browser_start",
            "active_origin",
            "credential_fill",
            "desktop_save",
            "desktop_info",
            "state_walk",
            "state_apply",
            "state_swap",
            "state_place",
            "state_discard",
            "state_read",
            "state_write",
            "exec",
            "flows_scan",
            "flows_read",
            "flows_write",
            "flows_remove",
            "flows_mark",
            "flows_index",
            "flows_wait",
        ];
        for n in sent.chain(internal.map(str::to_owned)) {
            assert!(names.contains(&n.as_str()), "the spec lacks {n}");
        }
        for t in spec["tools"].as_array().unwrap() {
            assert_eq!(t["mcp"], false, "serve is the box's only MCP front: {t}");
        }
    }

    #[test]
    fn a_missing_directory_has_no_plugins() {
        assert!(load(Path::new("/nonexistent/tools.d")).is_empty());
    }
}
