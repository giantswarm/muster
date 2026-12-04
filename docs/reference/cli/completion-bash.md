# muster completion bash

Generate the autocompletion script for bash

## Synopsis

Generate the autocompletion script for the bash shell.

This script depends on the 'bash-completion' package.
If it is not installed already, you can install it via your OS's package manager.

To load completions in your current shell session:

	source <(muster completion bash)

To load completions for every new session, execute once:

#### Linux:

	muster completion bash > /etc/bash_completion.d/muster

#### macOS:

	muster completion bash > $(brew --prefix)/etc/bash_completion.d/muster

You will need to start a new shell for this setup to take effect.


```
muster completion bash
```

## Options

```
  -h, --help[=true|false]              help for bash
      --no-descriptions[=true|false]   disable completion descriptions
```

## SEE ALSO

* [muster completion](completion.md)	 - Generate the autocompletion script for the specified shell
