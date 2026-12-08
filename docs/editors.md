# Editor setup

goplz speaks LSP on stdin and stdout, so you set it up like gopls. Each
setup below was tested in a clean home directory on Linux, on 2026-12-08,
with goplz built from main. The tests opened a small module and checked
three things: a type error shows as a diagnostic, hover shows the signature
and doc comment of a function, and go to definition jumps to that function
in another package.

The goplz binary must be on the PATH of the editor, or you give its full
path. The go command must be on that PATH too.

## Neovim

Tested with Neovim 0.11.7 and 0.12.7. Neovim 0.11 or later is needed for
`vim.lsp.config`. Put this in init.lua:

```lua
vim.lsp.config('goplz', {
  cmd = { 'goplz' },
  filetypes = { 'go', 'gomod', 'gowork' },
  root_markers = { 'go.work', 'go.mod', '.git' },
})
vim.lsp.enable('goplz')
```

If you also enable gopls, for example through nvim-lspconfig, disable it
for Go so that two servers do not answer the same requests.

## Helix

Tested with Helix 25.07.1. Put this in ~/.config/helix/languages.toml:

```toml
[language-server.goplz]
command = "goplz"

[[language]]
name = "go"
language-servers = ["goplz"]
```

Run `hx --health go` to see that Helix finds goplz.

## Emacs (eglot)

Tested with Emacs 31.1 and its built-in eglot, in go-mode (from MELPA) and
in go-ts-mode. Put this in your init file:

```elisp
(with-eval-after-load 'eglot
  (add-to-list 'eglot-server-programs '((go-mode go-ts-mode) . ("goplz"))))
```

Then run `M-x eglot` in a Go buffer, or add `eglot-ensure` to
`go-mode-hook` and `go-ts-mode-hook`.

## VS Code

Tested with Code - OSS 1.138.0 and the Go extension 0.58.0 (golang.go).
The Go extension starts goplz in place of gopls. Put this in settings.json:

```json
"go.alternateTools": {
  "gopls": "goplz"
}
```

The Go extension shows an empty gopls version in its output. goplz works
without one.

## Not verified yet

The setups below are expected to work, but nobody has tested them with
goplz yet. If you use one of these editors, open an issue and tell us if it
works.

### Zed

In settings.json:

```json
"lsp": {
  "gopls": {
    "binary": { "path": "/full/path/to/goplz" }
  }
}
```

### Sublime Text

Install the LSP package. Then put this in LSP.sublime-settings:

```json
"clients": {
  "goplz": {
    "enabled": true,
    "command": ["goplz"],
    "selector": "source.go"
  }
}
```

Disable LSP-gopls if it is installed.

### Emacs (lsp-mode)

```elisp
(setq lsp-go-gopls-server-path "goplz")
```
