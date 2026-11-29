# Third-party notices

bunshin's code is its own: the engine, the guest agent and the Go tools are written
from scratch and link nothing but the C library and the Go standard library. One thing
comes from elsewhere: the logos of other products.

## Logos of the agents in the console dock

`internal/connect/logos/` holds the logos of Claude Code, Codex, pi, Hermes Agent,
OpenClaw, OpenCode and Gemini, shown on the buttons that open those programs. The SVG files
come from [lobe-icons](https://github.com/lobehub/lobe-icons) (`@lobehub/icons-static-svg`
1.106.0, MIT). The logos themselves are trademarks of their owners (Anthropic, OpenAI,
Google and the respective projects). They are used only to identify those products, they
are not covered by bunshin's license, and bunshin is not affiliated with or endorsed
by any of them.

## At run time, not bundled

The desktop image is built on the user's computer from Debian packages (Xvfb, openbox,
tint2, Firefox ESR and their dependencies), each under its own license. bunshin does not
redistribute them. The guest kernel is provided by the user.
