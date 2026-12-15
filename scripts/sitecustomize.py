# -*- coding: utf-8 -*-
"""青龙子目录脚本公共路径引导(自动生效,无需 import)。

订阅拉取将脚本放在 /ql/data/scripts/<订阅别名>/scripts/ 下,而青龙顶层公共
模块(notify.py)在 /ql/data/scripts。Python 启动时会自动 import 本文件
(脚本目录位于 sys.path[0]),把顶层目录追加进 sys.path,使 `import notify`
在任意子目录脚本中可用。
"""
import os
import sys

_path = "/ql/data/scripts"
if os.path.isdir(_path) and _path not in sys.path:
    sys.path.append(_path)
