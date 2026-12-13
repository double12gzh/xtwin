Output "docs/assets/demo-team.gif"

Set Shell "bash"
Set FontSize 14
Set Width 1220
Set Height 420
Set Padding 20
Set BorderRadius 8
Set TypingSpeed 30ms
Set Framerate 20
Set Theme { "name": "XTwinCream", "black": "#2E3440", "red": "#BF616A", "green": "#2E7D32", "yellow": "#B45309", "blue": "#2563EB", "magenta": "#7C3AED", "cyan": "#0F766E", "white": "#E5E7EB", "brightBlack": "#6B7280", "brightRed": "#DC2626", "brightGreen": "#16A34A", "brightYellow": "#D97706", "brightBlue": "#3B82F6", "brightMagenta": "#8B5CF6", "brightCyan": "#0D9488", "brightWhite": "#F9FAFB", "background": "#FAF6EE", "foreground": "#2E3440", "selection": "#E5DEC9", "cursor": "#B45309" }

Hide
Type "export PS1='acme $ '"
Enter
Type "clear"
Enter
Sleep 200ms
Show

Type "xtwin doctor -w @rd"
Enter
Sleep 2.5s

Type "clear"
Enter
Sleep 200ms

Type `xtwin chat -w @rd "/triage Check auth-service release blocker"`
Enter
Sleep 2.5s

Type "clear"
Enter
Sleep 200ms

Type "xtwin approval list -w @rd"
Enter
Sleep 2.8s

Type "clear"
Enter
Sleep 200ms

Type "xtwin why req-demo-42 -w @rd"
Enter
Sleep 3.2s
