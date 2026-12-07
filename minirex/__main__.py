"""`python3 -m minirex ...`, or `python3 path/to/minirex ...` from a checkout without installing."""
import os
import sys

if not __package__:                     # run by path: make the package importable, not its contents
    sys.path[0] = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    from minirex.core import main
else:
    from .core import main

sys.exit(main())
