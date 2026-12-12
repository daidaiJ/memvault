#ifndef MV_JIEBA_FFI_H
#define MV_JIEBA_FFI_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/*
 * mv_init warms the embedded jieba dictionary. It is safe to call more than
 * once and returns 0.
 */
size_t mv_init(void);

/*
 * mv_tokenize segments UTF-8 text and writes newline-separated tokens.
 *
 * mode 0 uses the default cut, mode 1 uses search cut.
 *
 * The return value is always the required output size in bytes. If out is
 * NULL or cap is too small, nothing is written; call again with a larger
 * buffer. A return value of 0 means empty or invalid input.
 */
size_t mv_tokenize(const uint8_t *text, size_t len, uint32_t mode,
                   uint8_t *out, size_t cap);

#ifdef __cplusplus
}
#endif

#endif
