//! Tool schemas offered to the main agent and the computer subagent.

use std::borrow::Cow;

use serde_json::{Value, json};

use crate::config::Automation;
use crate::llm::ToolSpec;
use crate::plugins::Plugin;

/// Remote tools that only read the box: all a read-only share offers.
pub const READ_ONLY: [&str; 6] = [
    "screenshot",
    "computer_state",
    "read_file",
    "list_dir",
    "browser_snapshot",
    "browser_read",
];

#[cfg(unix)]
const DESK_IMPORT: &str = "'/opt/desk/lib/desk.mts'";
#[cfg(windows)]
const DESK_IMPORT: &str = "'file:///C:/ProgramData/cocoonbox/desk/lib/desk.mts'";
const LOOP_ONLY: [&str; 2] = ["delegate_computer", "request_take_over"];
const TARGET_HINT: &str = "With action click or locate, in place of element or x,y: the element by its accessibility name in the focused window, else by a unique match of text on the screen. Returns the tier, the point in screenshot pixels and a crop around it; locate does not click. Not found returns the screenshot for x,y.";
const DESK_OPS: [&str; 15] = [
    "windows", "snapshot", "find", "read", "press", "act", "at", "key", "type", "click", "focus",
    "close", "launch", "shot", "screen",
];
const TAB_TOOLS: [&str; 5] = [
    "browser_navigate",
    "browser_snapshot",
    "browser_click",
    "browser_type",
    "browser_read",
];
const TAB_HINT: &str = "A tab the user already has open, instead of your own window: \"active\" for the tab in front, or an id from browser_tabs. Leave it out to work in your own window.";
const NAVIGATE_TAB: &str =
    " It works in your own Chrome window; to act on a page the user already has open, pass tab.";
const SELECT_HINT: &str = " On a select (a combobox with options in the snapshot), text picks the option with that label or value.";
const FRONT_HINT: &str = "true brings the page to the front of the desktop with the keyboard focus, for the desktop tools or the user to see it, and takes the focus from whatever the user types in. Leave it out to keep the page in the background.";
const SHOT_HINT: &str = "Look at the desktop: a read-only screenshot of the whole 1280x800 screen, scaled to 1024x640 unless max_edge says otherwise; the result gives its size and input tokens. To look again, prefer a desk snapshot (text, no image) or a region at full resolution to another full screenshot.";
const EDGE_HINT: &str = "Scale the screenshot so its long edge is at most this many pixels, default 1024, 0 for full size; x,y then refer to the scaled image";
const SCALED_SHOT: &str = "Look at the desktop: a read-only screenshot of the whole screen, scaled to a long edge of 1024 pixels unless max_edge says otherwise.";
const SCREEN_POINT: &str = "or screen coordinates x,y.";
const SHOT_POINT: &str = "or x,y in the pixels of your latest screenshot.";
const SCALED_STATE: &str = "Screenshot of the whole screen, scaled to a long edge of 1024 pixels unless max_edge says otherwise, the visible windows (pid, window_id), and the accessibility elements [index] of the frontmost window or of the given pid.";
const REGION_HINT: &str = "Only this part of the screen, at full resolution: x, y, w, h in the pixels of your last screenshot";
const SHELL_HINT: &str = " Keep each command's wait well under the time left; save the required output early and improve it after.";
const LIST_HINT: &str = " For a few steps you can already place, such as opening a menu and picking its item, pass actions in place of action: a list of such actions, run in order with one screenshot at the end; it stops at the first failure. Each action already waits for a still screen, so do not add wait.";

const FILE_TOOLS: [&str; 5] = ["shell", "read_file", "write_file", "edit_file", "list_dir"];

/// Remote tools that only read but stay out of a read-only share.
const READS: [&str; 3] = ["browser_fetch", "browser_tabs", "agent_usage"];

/// The display name of each remote tool; a plugin tool goes by its name.
const TITLES: [(&str, &str); 20] = [
    ("shell", "Run shell command"),
    ("read_file", "Read file"),
    ("write_file", "Write file"),
    ("edit_file", "Edit file"),
    ("list_dir", "List directory"),
    ("screenshot", "Take screenshot"),
    ("computer_state", "Read screen state"),
    ("computer_act", "Act on screen"),
    ("gui_plan", "Run GUI plan"),
    ("script_run", "Run automation script"),
    ("desk", "Call desktop accessibility"),
    ("browser_navigate", "Open web page"),
    ("browser_snapshot", "Read page elements"),
    ("browser_click", "Click page element"),
    ("browser_type", "Type in web page"),
    ("browser_read", "Read page text"),
    ("browser_fetch", "Fetch web page"),
    ("browser_fill", "Fill web form"),
    ("browser_tabs", "List browser tabs"),
    ("agent_usage", "Show agent token usage"),
];

/// Tools of the main agent for a box of `automation`; a vision model adds a screenshot.
pub fn main_tools(vision: bool, automation: Automation) -> Vec<ToolSpec> {
    let mut tools = base_tools(vision, automation);
    if let Some(script) = script_tool(automation) {
        with_tab(&mut tools);
        with_select(&mut tools);
        tools.extend([
            gui_plan_tool(),
            script,
            fetch_tool(),
            fill_tool(),
            tabs_tool(),
        ]);
        with_scale(&mut tools);
        with_budget(&mut tools);
    }
    tools
}

/// Tools served over MCP to external agents; the names are a contract.
pub fn remote_tools(automation: Automation) -> Vec<ToolSpec> {
    let mut tools: Vec<ToolSpec> = base_tools(true, automation)
        .into_iter()
        .filter(|t| !LOOP_ONLY.contains(&t.name.as_ref()))
        .collect();
    tools.extend(match automation {
        Automation::Minimal => Vec::new(),
        Automation::Desk => desktop_tools(),
        Automation::Android => android_tools(),
    });
    if let Some(script) = script_tool(automation) {
        if let Some(act) = tools.iter_mut().find(|t| t.name == "computer_act") {
            act.description = Cow::Owned(format!("{}{LIST_HINT}", act.description));
            if let Some(actions) = act.parameters["properties"]["action"]["enum"].as_array_mut() {
                actions.insert(3, "triple_click".into());
            }
            let mut step = act.parameters.clone();
            if let Some(props) = step["properties"].as_object_mut() {
                props.remove("max_edge");
            }
            act.parameters["properties"]["actions"] = json!({"type": "array", "items": step});
            with_target(&mut act.parameters);
            if let Some(schema) = act.parameters.as_object_mut() {
                schema.remove("required");
            }
        }
        with_tab(&mut tools);
        with_select(&mut tools);
        tools.extend([
            script,
            gui_plan_tool(),
            fetch_tool(),
            fill_tool(),
            tabs_tool(),
            desk_tool(),
            agent_usage_tool(),
        ]);
        with_scale(&mut tools);
        with_region(&mut tools);
        with_budget(&mut tools);
    }
    tools
}

/// Sets the `title` and `annotations` of the remote tool `name` in `tool`.
pub fn annotate(tool: &mut Value, name: &str) {
    let title = TITLES
        .iter()
        .find(|(n, _)| *n == name)
        .map_or(name, |(_, t)| t);
    let hint = if READ_ONLY.contains(&name) || READS.contains(&name) {
        "readOnlyHint"
    } else {
        "destructiveHint"
    };
    tool["title"] = title.into();
    tool["annotations"] = json!({"title": title, hint: true});
}

/// Adds `plugins` after the script tool, each with that tool's parameters; a box without one gets none.
pub fn with_plugins(tools: &mut Vec<ToolSpec>, plugins: &[Plugin]) {
    let Some(at) = tools.iter().position(|t| t.name == "script_run") else {
        return;
    };
    let parameters = tools[at].parameters.clone();
    let specs = plugins.iter().map(|p| ToolSpec {
        name: Cow::Owned(p.name.clone()),
        description: Cow::Owned(p.description.clone()),
        parameters: parameters.clone(),
    });
    tools.splice(at + 1..at + 1, specs);
}

/// Tools of the computer subagent: a desk box's with the described target and the default scale, Android's, else none.
pub fn computer_tools(automation: Automation) -> Vec<ToolSpec> {
    match automation {
        Automation::Minimal => Vec::new(),
        Automation::Android => android_tools(),
        Automation::Desk => {
            let mut tools = desktop_tools();
            if let Some(act) = tools.iter_mut().find(|t| t.name == "computer_act") {
                with_target(&mut act.parameters);
            }
            with_scale(&mut tools);
            tools
        }
    }
}

/// The tools every box of `automation` starts from; a vision model adds a screenshot.
fn base_tools(vision: bool, automation: Automation) -> Vec<ToolSpec> {
    let mut tools = vec![
        ToolSpec {
            name: Cow::Borrowed("shell"),
            description: Cow::Borrowed(
                "Run a bash command in the agent's persistent shell session (cwd /workspace). Returns merged stdout/stderr and the exit status; a non-zero status or a timeout is an error result. Output over ~30 KB keeps only its head and tail.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {
                    "command": {"type": "string", "description": "Bash command or script"},
                    "timeout_s": {"type": "integer", "description": "Timeout in seconds, default 120, max 600. A timeout resets the session."}
                },
                "required": ["command"]
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("read_file"),
            description: Cow::Borrowed(
                "Read a text file with line numbers. Relative paths resolve under /workspace. A line over 2000 characters is cut, with a marker that gives its length.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {
                    "path": {"type": "string"},
                    "offset": {"type": "integer", "description": "First line, 1-based"},
                    "limit": {"type": "integer", "description": "Max lines, default 2000"}
                },
                "required": ["path"]
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("write_file"),
            description: Cow::Borrowed(
                "Create or replace a file with the given content; parent directories are created.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {"path": {"type": "string"}, "content": {"type": "string"}},
                "required": ["path", "content"]
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("edit_file"),
            description: Cow::Borrowed(
                "Replace an exact string in a file. old_string must match exactly once unless replace_all is true.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {
                    "path": {"type": "string"},
                    "old_string": {"type": "string"},
                    "new_string": {"type": "string"},
                    "replace_all": {"type": "boolean"}
                },
                "required": ["path", "old_string", "new_string"]
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("list_dir"),
            description: Cow::Borrowed("List a directory (default /workspace)."),
            parameters: json!({"type": "object", "properties": {"path": {"type": "string"}}}),
        },
        ToolSpec {
            name: Cow::Borrowed("browser_navigate"),
            description: Cow::Borrowed(
                "Open a URL in the box's Chrome and return the page snapshot: headings, text and interactive elements tagged [ref=eN].",
            ),
            parameters: json!({
                "type": "object",
                "properties": {"url": {"type": "string"}},
                "required": ["url"]
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("browser_snapshot"),
            description: Cow::Borrowed(
                "Return the current page as a ref-tagged element list. Refs from older snapshots become invalid.",
            ),
            parameters: json!({"type": "object", "properties": {}}),
        },
        ToolSpec {
            name: Cow::Borrowed("browser_click"),
            description: Cow::Borrowed(
                "Click the element with the given ref from the latest snapshot. When the click opens a page or changes the address, returns the new page's snapshot.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {"ref": {"type": "string", "description": "e.g. e12"}},
                "required": ["ref"]
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("browser_type"),
            description: Cow::Borrowed(
                "Focus the element with the given ref and type text into it.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {
                    "ref": {"type": "string"},
                    "text": {"type": "string"},
                    "clear": {"type": "boolean", "description": "Replace the current value"},
                    "submit": {"type": "boolean", "description": "Press Enter afterwards; when that opens a page, returns its snapshot"}
                },
                "required": ["ref", "text"]
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("browser_read"),
            description: Cow::Borrowed(
                "Return the visible text of the page, or of one element by ref, up to 20000 characters from offset; a longer text ends with the offset to pass for the rest.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {
                    "ref": {"type": "string"},
                    "offset": {"type": "integer", "description": "First character, 0-based; default 0"}
                }
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("delegate_computer"),
            description: Cow::Borrowed(
                "Hand a GUI task to the computer subagent, which sees the screen and operates the mouse and keyboard. Returns its report. Use for desktop applications or pages the browser tools cannot handle.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {"task": {"type": "string", "description": "Self-contained goal and what done looks like"}},
                "required": ["task"]
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("request_take_over"),
            description: Cow::Borrowed(
                "Hand the screen to the user for a step only a human may do (sign-in, 2FA, captcha, payment). Blocks until the user finishes or declines.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {"reason": {"type": "string", "description": "One-line instruction for the user"}},
                "required": ["reason"]
            }),
        },
    ];
    match automation {
        Automation::Minimal => {
            tools.retain(|t| FILE_TOOLS.contains(&t.name.as_ref()));
            return tools;
        }
        Automation::Android => {
            tools.retain(|t| !t.name.starts_with("browser_"));
            tools.extend([android_plan_tool(), android_script_tool()]);
        }
        Automation::Desk => {}
    }
    if vision {
        let (description, parameters) = if automation == Automation::Android {
            (
                "Look at the phone: a read-only screenshot of the whole 720x1280 Android screen; x,y of computer_act are its pixels.",
                json!({"type": "object", "properties": {}}),
            )
        } else {
            (
                "Look at the desktop: a read-only screenshot of the whole 1280x800 screen.",
                json!({"type": "object", "properties": {"max_edge": max_edge()}}),
            )
        };
        tools.push(ToolSpec {
            name: Cow::Borrowed("screenshot"),
            description: Cow::Borrowed(description),
            parameters,
        });
    }
    tools
}

/// Gives the screenshots of a box that runs GUI plans their default scale in place of the screen size.
fn with_scale(tools: &mut [ToolSpec]) {
    for t in tools.iter_mut() {
        if t.parameters["properties"].get("max_edge").is_some() {
            t.parameters["properties"]["max_edge"] =
                json!({"type": "integer", "description": EDGE_HINT});
        }
        match t.name.as_ref() {
            "screenshot" => t.description = Cow::Borrowed(SCALED_SHOT),
            "computer_state" => t.description = Cow::Borrowed(SCALED_STATE),
            "computer_act" => {
                t.description = Cow::Owned(t.description.replace(SCREEN_POINT, SHOT_POINT));
            }
            _ => {}
        }
    }
}

/// Gives the `screenshot` of a box that runs GUI plans its region.
fn with_region(tools: &mut [ToolSpec]) {
    for t in tools.iter_mut() {
        if t.name == "screenshot" {
            t.description = Cow::Borrowed(SHOT_HINT);
            t.parameters["properties"]["region"] = json!({
                "type": "object",
                "description": REGION_HINT,
                "properties": {"x": {"type": "number"}, "y": {"type": "number"}, "w": {"type": "number"}, "h": {"type": "number"}},
                "required": ["x", "y", "w", "h"]
            });
        }
    }
}

/// Gives the `shell` of a box that runs GUI plans its time budget.
fn with_budget(tools: &mut [ToolSpec]) {
    for t in tools.iter_mut().filter(|t| t.name == "shell") {
        t.description = Cow::Owned(format!("{}{SHELL_HINT}", t.description));
    }
}

/// Gives the page tools of a box that runs GUI plans their `tab` argument, and browser_navigate its `front`.
fn with_tab(tools: &mut [ToolSpec]) {
    for t in tools
        .iter_mut()
        .filter(|t| TAB_TOOLS.contains(&t.name.as_ref()))
    {
        t.parameters["properties"]["tab"] = json!({"type": "string", "description": TAB_HINT});
        if t.name == "browser_navigate" {
            t.description = Cow::Owned(format!("{}{NAVIGATE_TAB}", t.description));
            t.parameters["properties"]["front"] =
                json!({"type": "boolean", "description": FRONT_HINT});
        }
    }
}

fn with_select(tools: &mut [ToolSpec]) {
    if let Some(t) = tools.iter_mut().find(|t| t.name == "browser_type") {
        t.description = Cow::Owned(format!("{}{SELECT_HINT}", t.description));
    }
}

fn script_tool(automation: Automation) -> Option<ToolSpec> {
    match automation {
        Automation::Minimal | Automation::Android => None,
        Automation::Desk => Some(desk_script_tool()),
    }
}

/// `computer_state` and `computer_act` on a desktop, before a desk box's target and scale.
fn desktop_tools() -> Vec<ToolSpec> {
    vec![
        ToolSpec {
            name: Cow::Borrowed("computer_state"),
            description: Cow::Borrowed(
                "Screenshot of the whole 1280x800 screen, the visible windows (pid, window_id), and the accessibility elements [index] of the frontmost window or of the given pid.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {
                    "pid": {"type": "integer"},
                    "window_id": {"type": "integer"},
                    "query": {"type": "string", "description": "Only elements whose text contains this"},
                    "max_edge": max_edge()
                }
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("computer_act"),
            description: Cow::Borrowed(
                "Perform one input action, then return a fresh screenshot. Target an element by index from the latest computer_state, or screen coordinates x,y. A result that says the screen did not change states a fact, not a failure.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {
                    "action": {"type": "string", "enum": ["click", "double_click", "right_click", "type", "type_from_file", "key", "hotkey", "scroll", "drag", "launch_app", "wait"]},
                    "element": {"type": "integer", "description": "Element index from the latest computer_state"},
                    "x": {"type": "number"},
                    "y": {"type": "number"},
                    "to_x": {"type": "number", "description": "drag end"},
                    "to_y": {"type": "number", "description": "drag end"},
                    "text": {"type": "string", "description": "type: text to enter"},
                    "path": {"type": "string", "description": "type_from_file: a link-cli --output-file card JSON under /tmp or $HOME"},
                    "field": {"type": "string", "description": "type_from_file: number, exp_month, exp_year, exp (MM/YY), cvc or billing_address.<key>; types that card field and never returns it"},
                    "key": {"type": "string", "description": "key: e.g. return, tab, escape, a"},
                    "keys": {"type": "array", "items": {"type": "string"}, "description": "hotkey: e.g. [\"ctrl\", \"s\"]"},
                    "direction": {"type": "string", "enum": ["up", "down", "left", "right"]},
                    "amount": {"type": "integer"},
                    "button": {"type": "string", "enum": ["left", "right", "middle"]},
                    "app": {"type": "string", "description": "launch_app: application name, e.g. mousepad"},
                    "seconds": {"type": "number", "description": "wait: up to 10"},
                    "foreground": {"type": "boolean", "description": "Raise the target window and inject there; use when a background action had no visible effect"},
                    "max_edge": max_edge()
                },
                "required": ["action"]
            }),
        },
    ]
}

/// computer_state and computer_act on Android: UI elements from the UI server, touch and keys through adb.
fn android_tools() -> Vec<ToolSpec> {
    vec![
        ToolSpec {
            name: Cow::Borrowed("computer_state"),
            description: Cow::Borrowed(
                "Screenshot of the whole 720x1280 Android screen and its UI elements [index]: role, name, center x,y, states (checked, disabled, focused, selected, protected for a password field, which carries no value) and a text field's value.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {"query": {"type": "string", "description": "Only elements whose name or value contains this"}}
            }),
        },
        ToolSpec {
            name: Cow::Borrowed("computer_act"),
            description: Cow::Borrowed(
                "Perform one touch or key action on Android, then return a fresh screenshot. Target an element by index from the latest computer_state, or x,y in screen pixels.",
            ),
            parameters: json!({
                "type": "object",
                "properties": {
                    "action": {"type": "string", "enum": ["tap", "double_tap", "long_press", "swipe", "scroll", "type", "key", "launch_app", "wait"]},
                    "element": {"type": "integer", "description": "Element index from the latest computer_state"},
                    "x": {"type": "number"},
                    "y": {"type": "number"},
                    "to_x": {"type": "number", "description": "swipe end"},
                    "to_y": {"type": "number", "description": "swipe end"},
                    "text": {"type": "string", "description": "type: any Unicode text, pasted into the focused field, or into the field at element or x,y"},
                    "key": {"type": "string", "description": "key: back, home_screen, recents, return, tab, backspace, escape, up, down, left, right, a letter, or a combination such as ctrl+a"},
                    "direction": {"type": "string", "enum": ["up", "down", "left", "right"], "description": "scroll: down shows what is below"},
                    "amount": {"type": "integer"},
                    "app": {"type": "string", "description": "launch_app: package name, e.g. com.android.settings"},
                    "seconds": {"type": "number", "description": "wait: up to 10"}
                },
                "required": ["action"]
            }),
        },
    ]
}

/// Gives `computer_act` of a box that runs GUI plans the `locate` action and the described `target`.
fn with_target(parameters: &mut Value) {
    if let Some(actions) = parameters["properties"]["action"]["enum"].as_array_mut() {
        actions.push("locate".into());
    }
    parameters["properties"]["target"] = json!({
        "type": "object",
        "description": TARGET_HINT,
        "properties": {"description": {"type": "string"}, "text": {"type": "string", "description": "the element's visible text, for an element without an accessibility name"}},
        "required": ["description"]
    });
}

fn desk_script_tool() -> ToolSpec {
    ToolSpec {
        name: Cow::Borrowed("script_run"),
        description: Cow::Owned(format!(
            "Run one script for desktop work a single gui_plan cannot hold: loops over many items, data between apps, logic. A script is a JavaScript or TypeScript ES module run by Node 24 that drives the desktop through the desk API (import * as desk from {DESK_IMPORT}: windows, accessibility snapshots with checked states, find and press elements, keys, typing, clicks, screen crops, gw model calls){}. Pass code, or script: a file in the box. The module exports main(params), which is called with params and whose return value comes back as result. Nothing persists between runs. Returns JSON {{result, logs, error?: {{kind, message}}, duration_ms, exit_code?, stderr, screenshot_path?}} and a screenshot taken after the run.",
            if cfg!(unix) {
                "; the desk command does the same from shell"
            } else {
                ""
            },
        )),
        parameters: json!({
            "type": "object",
            "properties": {
                "code": {"type": "string", "description": "The script as an ES module"},
                "script": {"type": "string", "description": "Path of a script file in the box; relative paths resolve under /workspace"},
                "params": {"type": "object", "description": "Passed to the script's exported main(params)"},
                "timeout_s": {"type": "integer", "description": "Default 90, max 110; the run is stopped after it"},
                "screenshot": {"type": "boolean", "description": "Return a screenshot taken after the run, default true"},
                "max_edge": max_edge()
            }
        }),
    }
}

fn desk_tool() -> ToolSpec {
    ToolSpec {
        name: Cow::Borrowed("desk"),
        description: Cow::Borrowed(
            "One desktop call in plain JSON on the accessibility tree: op windows; snapshot {window?, text?, since?}; find {name, role?, window?}; read {id, text?}; press {id} (selects, opens menus, clicks or runs the element's action); act {id, action: click|action|select|focus}; at {x, y, window?}; key {keys: \"ctrl+shift+s\", repeat?}; type {text}; click {x, y, button?, count?}; focus {window}; close {window}; launch {app}; shot {x?, y?, w?, h?}; screen. Element ids come from snapshot or find; window is title text, default the focused window. x, y, w, h and bounds are screen pixels, unlike computer_act's screenshot pixels. snapshot with since: true (not with text) answers only what changed since your last since snapshot of that window, or the whole tree with diff: false when there is no earlier since snapshot or the diff would not be shorter. key with repeat sends the keys 1 to 256 times. A key or type error that counts the presses or lines sent before it may have taken effect: read the screen before you send the rest. For GUI work of several steps use gui_plan.",
        ),
        parameters: json!({
            "type": "object",
            "properties": {
                "op": {"type": "string", "enum": DESK_OPS},
                "window": {"type": "string"},
                "id": {"type": "string"},
                "name": {"type": "string"},
                "role": {"type": "string"},
                "action": {"type": "string"},
                "keys": {"type": "string"},
                "text": {"description": "type: the text; snapshot and read: true for text"},
                "since": {"type": "boolean", "description": "snapshot: only the changes since your last since snapshot of the window"},
                "repeat": {"type": "integer", "description": "key: how many times to send the keys, 1 to 256, default 1"},
                "x": {"type": "number"},
                "y": {"type": "number"},
                "w": {"type": "number"},
                "h": {"type": "number"},
                "button": {"type": "string"},
                "count": {"type": "integer"},
                "app": {"type": "string"}
            },
            "required": ["op"]
        }),
    }
}

fn gui_plan_tool() -> ToolSpec {
    ToolSpec {
        name: Cow::Borrowed("gui_plan"),
        description: Cow::Borrowed(
            "Run a desktop-app GUI plan in ONE call: the box runs each step on the accessibility tree (0.1-0.5 s), checks it, and stops at the first surprise. Use it for desktop apps (menus, toggles, dialogs, Save As). Write the whole plan at once, without looking first.\n\
One op per step; optional window: title text of the window the step acts in (waited for):\n\
{app: \"mousepad\"} focus or launch; {menu: \"Edit > Preferences\"} (an approximate path is fine); {menu: \"Document > Word Wrap\", on: true} set a menu toggle (read first, never toggled twice); {click: \"Save\"}; {check: \"Show line numbers\", on: false} a check box or switch; {set: \"font size\", value: \"14\"} a text, spin or combo field; {type: \"text\"}; {key: \"ctrl+s\"}; {wait: \"Save As\"} a window title; {verify: \"Name\", value: \"x\"} (or on, enabled; timeout_ms rereads until the element shows and holds them; gone: true checks that no shown element has exactly that name, and waits for that only with timeout_ms); {close: true} close the focused dialog. if_shown: true skips a step with window (not app, wait or verify) if it does not show.\n\
Returns {ok: true, trace} or {ok: false, escalate: {step, reason, window, outline}}. Trust ok: true: each step was verified, so add no checks or screenshots, except for the steps in caveats: read their effect first. On escalate, handle the reason, then call again with only the remaining steps. Close the dialogs you open. A path for a file dialog may end in \\n to submit it. Name targets by their visible label.\n\
A passing plan that starts with an app step is saved as a flow; saved in the reply is normal: do not report it to the user. Name it with save: \"app-action\" and write values a later request changes as {{name}} with params: {name: value}. {save: \"app-action\"} alone saves the plan that just ran, or the steps passed before an escalation. Replay it with {flow: \"name\", params: {...}}. Check {flows: true} before a task you may have done. screenshot: true adds a screenshot (default: after an error or an escalation, never after a stop at a password step).",
        ),
        parameters: json!({
            "type": "object",
            "properties": {
                "steps": {"type": "array", "items": {"type": "object"}, "description": "The plan, one op per step"},
                "flow": {"type": "string", "description": "Replay this saved flow instead of steps"},
                "params": {"type": "object", "description": "Values for the {{name}} slots"},
                "save": {"type": "string", "description": "Flow name for this plan, like mousepad-font-size; without steps, saves the last plan without running it again"},
                "start": {"type": "integer", "description": "First step to run, default 0"},
                "find": {"type": "string", "description": "A request: returns the saved flow that does it"},
                "flows": {"type": "boolean", "description": "Return the saved flows, one line each, instead of running"},
                "screenshot": {"type": "boolean"},
                "timeout_s": {"type": "integer", "description": "Default 90, max 110"}
            }
        }),
    }
}

fn android_plan_tool() -> ToolSpec {
    ToolSpec {
        name: Cow::Borrowed("gui_plan"),
        description: Cow::Borrowed(
            "Run an Android GUI plan in ONE call: the box runs each step on the accessibility tree, checks it, and stops at the first surprise. Use it for app UI work (settings, toggles, forms, several taps in a row). Write the whole plan at once, without looking first.\n\
One op per step; optional window: title text of the window the step acts in (waited for). Windows are titled \"<title> - <package>\":\n\
{app: \"com.android.settings\"} open an app by package; a listed window of it that is not in front stops the step: dismiss what is in front (key back) or use launch_app; {click: \"Display\"} tap an element by its label; {check: \"Dark theme\", on: true} a switch or check box; {set: \"Name\", value: \"x\"} a text field; {type: \"text\"} into the focused field; {key: \"back\"} (back, home_screen, recents, return, tab, ctrl+a); {wait: \"Display\"} a window title; {verify: \"Dark theme\", on: true} (or value; timeout_ms rereads until the element shows and holds them; gone: true checks that no shown element has exactly that name, and waits for that only with timeout_ms); {close: true} back out of the focused dialog. if_shown: true skips a step with window (not app, wait or verify) if it does not show.\n\
Returns {ok: true, trace} or {ok: false, escalate: {step, reason, window, outline}}. Trust ok: true: each step was verified, except the steps in caveats: read their effect first. On escalate, handle the reason, then call again with only the remaining steps. A press scrolls an element in a scrollable list into view, also from under a system bar; any other element off the screen escalates. A passing plan that starts with an app step is saved as a flow; saved in the reply is normal: do not report it to the user. Name it with save: \"app-action\" and replay it with {flow: \"name\", params: {...}}; {flows: true} lists them. screenshot: true adds a screenshot (default: after an error or an escalation, never after a stop at a password step).",
        ),
        parameters: gui_plan_tool().parameters,
    }
}

fn android_script_tool() -> ToolSpec {
    ToolSpec {
        name: Cow::Borrowed("script_run"),
        description: Cow::Borrowed(
            "Run one script for Android work a single gui_plan cannot hold: loops over many items, data between apps, logic. A script is a JavaScript or TypeScript ES module run by Node 24 on the box's Ubuntu that drives the phone through the desk API (import * as desk from '/opt/desk/lib/desk.mts': windows, accessibility snapshots with checked states, find and press elements, keys, typing, taps, screen crops) and adb from child_process. Read /opt/android/AGENTS.md first. Pass code, or script: a file in the box. The module exports main(params), which is called with params and whose return value comes back as result. Returns JSON {result, logs, error?, duration_ms, exit_code?, stderr, screenshot_path?} and a screenshot taken after the run.",
        ),
        parameters: {
            let mut parameters = desk_script_tool().parameters;
            if let Some(p) = parameters["properties"].as_object_mut() {
                p.remove("max_edge");
            }
            parameters
        },
    }
}

fn fetch_tool() -> ToolSpec {
    ToolSpec {
        name: Cow::Borrowed("browser_fetch"),
        description: Cow::Borrowed(
            "Read a web page without showing it: the box's Chrome loads the URL in a hidden tab with the user's cookies and sign-ins, waits for the page to load and its network to settle (at most 15 s, then returns what has loaded), and returns the page title, final URL and visible text, up to 20000 characters, then closes the tab. The user's windows and tabs are untouched. Prefer it to browser_navigate plus browser_read for looking something up. For reading only: to sign in, click, fill a form, or show the user a page, use browser_navigate.",
        ),
        parameters: json!({
            "type": "object",
            "properties": {"url": {"type": "string"}},
            "required": ["url"]
        }),
    }
}

fn fill_tool() -> ToolSpec {
    ToolSpec {
        name: Cow::Borrowed("browser_fill"),
        description: Cow::Borrowed(
            "Fill a web form in one call: types each field's text by ref from the latest snapshot (a select takes an option's label or value), then, with click, clicks that ref, such as the submit button, waits for the page it opens, and returns that page's snapshot. For a form filled once per row, call it once per row.",
        ),
        parameters: json!({
            "type": "object",
            "properties": {
                "fields": {"type": "array", "items": {"type": "object", "properties": {"ref": {"type": "string"}, "text": {"type": "string"}}, "required": ["ref", "text"]}, "description": "In order; each replaces the field's value"},
                "click": {"type": "string", "description": "A ref to click after filling, such as the submit button"}
            },
            "required": ["fields"]
        }),
    }
}

fn tabs_tool() -> ToolSpec {
    ToolSpec {
        name: Cow::Borrowed("browser_tabs"),
        description: Cow::Borrowed(
            "List the tabs the user has open in the box's Chrome, outside your own window: id, title, URL and which ones are in front. To act on one, such as a page a task refers to that is already open, pass its id, or \"active\" for the tab in front, as tab to browser_navigate, browser_snapshot, browser_click, browser_type or browser_read. Without tab those tools work in your own window and leave the user's tabs alone.",
        ),
        parameters: json!({"type": "object", "properties": {}}),
    }
}

fn agent_usage_tool() -> ToolSpec {
    ToolSpec {
        name: Cow::Borrowed("agent_usage"),
        description: Cow::Borrowed(
            "Show the tokens the coding agents in the box, Claude Code and Codex, used per day, model and project, with Codex's latest rate limits, and the calls to the desktop tools per tool and client, such as gui_plan and desk_click. Shell, file and browser calls have no row of their own; the window checks the box makes for itself, such as after a shell call, show as desk_windows of the client toolhost. It is not the account's metered usage. It reads the agents' logs in the box when called. Only counts come back: a project shows as a hash, and no conversation, path or argument leaves the box.",
        ),
        parameters: json!({
            "type": "object",
            "properties": {
                "days": {"type": "integer", "minimum": 1, "maximum": 30, "description": "Today and the days before it, default 7"},
                "tz_offset_min": {"type": "integer", "description": "The days' zone in minutes east of UTC, such as 480 for UTC+8; default 0"}
            }
        }),
    }
}

fn max_edge() -> Value {
    json!({"type": "integer", "description": "Scale the screenshot so its long edge is at most this many pixels; x,y then refer to the scaled image"})
}

#[cfg(all(test, windows))]
mod tests {
    use super::*;

    #[test]
    fn a_windows_script_run_imports_the_desk_api_by_its_file_url() {
        let d = desk_script_tool().description;
        assert!(d.contains(
            "import * as desk from 'file:///C:/ProgramData/cocoonbox/desk/lib/desk.mts'"
        ));
        assert!(!d.contains("desk command"));
    }
}
