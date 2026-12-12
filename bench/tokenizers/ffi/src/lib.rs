//! Minimal C ABI around jieba-rs used by both the cgo and purego bindings.
//!
//! The caller supplies the output buffer. `mv_tokenize` always returns the
//! required byte count; if it is larger than `cap`, nothing is written and the
//! caller retries with a bigger buffer. Tokens are newline separated.

use std::sync::OnceLock;

use jieba_rs::Jieba;

static JIEBA: OnceLock<Jieba> = OnceLock::new();

fn engine() -> &'static Jieba {
    JIEBA.get_or_init(Jieba::new)
}

/// Warm the dictionary before the first measured call.
#[no_mangle]
pub extern "C" fn mv_init() -> usize {
    let _ = engine();
    0
}

/// Tokenize UTF-8 text. `mode` 0 is default cut, 1 is search cut.
///
/// # Safety
/// `text` must point to `len` readable bytes; `out` must point to `cap`
/// writable bytes when `cap` is non-zero.
#[no_mangle]
pub unsafe extern "C" fn mv_tokenize(
    text: *const u8,
    len: usize,
    mode: u32,
    out: *mut u8,
    cap: usize,
) -> usize {
    if text.is_null() || len == 0 {
        return 0;
    }
    let input = std::slice::from_raw_parts(text, len);
    let input = match std::str::from_utf8(input) {
        Ok(s) => s,
        Err(_) => return 0,
    };
    let search = mode == 1;
    let tokens = engine().cut(input, search);
    let mut needed = 0usize;
    for (i, tok) in tokens.iter().enumerate() {
        if i > 0 {
            needed += 1;
        }
        needed += tok.word.len();
    }
    if out.is_null() || cap < needed {
        return needed;
    }
    let mut pos = 0usize;
    let dst = std::slice::from_raw_parts_mut(out, cap);
    for (i, tok) in tokens.iter().enumerate() {
        if i > 0 {
            dst[pos] = b'\n';
            pos += 1;
        }
        dst[pos..pos + tok.word.len()].copy_from_slice(tok.word.as_bytes());
        pos += tok.word.len();
    }
    needed
}
