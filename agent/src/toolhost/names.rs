//! File names of the state layer as text: a byte that is not UTF-8 travels as one private-use character.

use std::borrow::Cow;
use std::ffi::OsStr;
use std::path::{Path, PathBuf};

use serde::{Deserialize, Deserializer};

#[cfg(unix)]
const ESCAPES: std::ops::RangeInclusive<char> = '\u{10fe80}'..='\u{10feff}';

/// `name` as text that [`native`] turns back into the same name; an escape character in a name is itself escaped.
#[cfg(unix)]
pub fn text(name: &OsStr) -> String {
    use std::os::unix::ffi::OsStrExt;
    if let Some(plain) = name.to_str().filter(|s| !s.contains(is_escape)) {
        return plain.to_owned();
    }
    let mut out = String::new();
    for chunk in name.as_bytes().utf8_chunks() {
        for c in chunk.valid().chars() {
            if is_escape(c) {
                out.extend(c.encode_utf8(&mut [0; 4]).bytes().filter_map(escape));
            } else {
                out.push(c);
            }
        }
        out.extend(chunk.invalid().iter().copied().filter_map(escape));
    }
    out
}

#[cfg(windows)]
pub fn text(name: &OsStr) -> String {
    name.to_string_lossy().into_owned()
}

/// The path that `text` stands for.
#[cfg(unix)]
pub fn native(text: &str) -> Cow<'_, Path> {
    use std::os::unix::ffi::OsStringExt;
    if !text.contains(is_escape) {
        return Cow::Borrowed(Path::new(text));
    }
    let mut bytes = Vec::with_capacity(text.len());
    for c in text.chars() {
        if is_escape(c) {
            bytes.push(u32::from(c).to_le_bytes()[0]);
        } else {
            bytes.extend_from_slice(c.encode_utf8(&mut [0; 4]).as_bytes());
        }
    }
    Cow::Owned(std::ffi::OsString::from_vec(bytes).into())
}

#[cfg(windows)]
pub fn native(text: &str) -> Cow<'_, Path> {
    Cow::Borrowed(Path::new(text))
}

/// Reads a path argument written as [`text`].
pub fn path<'de, D: Deserializer<'de>>(d: D) -> Result<PathBuf, D::Error> {
    Ok(native(&String::deserialize(d)?).into_owned())
}

#[cfg(unix)]
fn is_escape(c: char) -> bool {
    ESCAPES.contains(&c)
}

#[cfg(unix)]
fn escape(byte: u8) -> Option<char> {
    char::from_u32(0x10_fe00 | u32::from(byte))
}

#[cfg(all(test, unix))]
mod tests {
    use std::os::unix::ffi::OsStrExt;

    use super::*;

    #[test]
    fn every_name_comes_back_from_its_text_and_a_utf8_name_is_its_own_text() {
        let names: [&[u8]; 6] = [
            b"plain.txt",
            "\u{62a5}\u{544a}.pdf".as_bytes(),
            b"\xce\xc4\xbc\xfe.txt",
            b"a\xffb\xc3",
            "\u{10fe80}x\u{10feff}".as_bytes(),
            "\u{fffd}".as_bytes(),
        ];
        let mut texts = Vec::new();
        for name in names {
            let t = text(OsStr::from_bytes(name));
            assert_eq!(native(&t).as_os_str().as_bytes(), name, "{t:?}");
            assert!(!native(&t).as_os_str().as_bytes().contains(&b'/'));
            texts.push(t);
        }
        assert_eq!(texts[0], "plain.txt");
        assert_eq!(texts[1], "\u{62a5}\u{544a}.pdf");
        assert_eq!(texts[2], "\u{10fece}\u{13c}\u{10fefe}.txt");
    }
}
