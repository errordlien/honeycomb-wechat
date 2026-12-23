#!/usr/bin/python3
"""Prints what software can read in the WeChat window.

Names and messages are masked, so the output is safe to share: letters become
x, Chinese characters become 字 and digits become 0. What's left is their length
and punctuation, and the names of WeChat's own buttons. It never clicks or types anything.
"""

import os
import sys
import unicodedata


def join_session():
    """Find the accessibility bus when started with docker exec."""
    if "DBUS_SESSION_BUS_ADDRESS" in os.environ:
        return
    path = os.path.join(os.environ.get("XDG_RUNTIME_DIR", "/tmp/runtime"), "env")
    with open(path) as f:
        os.environ["DBUS_SESSION_BUS_ADDRESS"] = f.read().split("'")[1]


# Names WeChat itself gives to parts of its window, in Chinese and English.
OWN = set(
    """微信 Weixin WeChat wechat 导航 Navigation 通讯录 Contacts 收藏 Favorites 朋友圈 Moments
    小程序面板 手机 Phone 更多 More 会话 Chats 消息 Messages 搜索 Search 发送 Send 表情 Stickers
    截图 Screenshot 聊天记录 聊天信息 文件 Files 图片 视频 语音 登录 进入微信 切换账号 仅传输文件
    扫码登录 二维码 QR 设置 Settings 关闭 Close 最小化 Minimize 最大化 Maximize 返回 Back 取消 Cancel
    确定 OK [图片] [视频] [语音] [文件] [链接] [动画表情] [位置] [Photo] [Video] [Audio] [File] [Link]
    [Sticker] [Location] 消息免打扰 已置顶""".split()
)
OWN |= {"Log In", "Scan to log in", "Switch Account", "Chat History", "Chat Info", "Send File", "Voice Call", "Video Call"}


def mask_char(c):
    kind = unicodedata.category(c)
    if kind == "Nd":
        return "0"
    if kind[0] == "L":
        return "字" if unicodedata.east_asian_width(c) in "WF" else "x"
    if kind[0] in "PZ" or c == "\n":
        return c
    return "?"


def mask(text, role):
    # A person can be called Phone and a message can say OK, so lists of chats
    # and messages keep only WeChat's own [Photo] style labels.
    def own(line):
        return line in OWN and (role != "list item" or line.startswith("["))

    lines = (line if own(line) else "".join(map(mask_char, line)) for line in text.split("\n"))
    return "\n".join(lines)


def walk(node, depth, seen):
    if node is None or depth > 60:
        return
    seen["nodes"] += 1
    role = node.get_role_name()
    seen["roles"][role] = seen["roles"].get(role, 0) + 1
    name = node.get_name() or ""
    states = node.get_state_set()
    details = [i for i in node.get_interfaces() if i not in ("Accessible", "Component", "Collection")]
    if states.contains(Atspi.StateType.SHOWING):
        details.append("showing")
    if states.contains(Atspi.StateType.EDITABLE):
        details.append("editable")
    try:
        box = node.get_extents(Atspi.CoordType.SCREEN)
        details.append(f"{box.width}x{box.height}+{box.x}+{box.y}")
    except GLib.Error:
        pass
    # Empty containers only make the outline longer.
    if name or role not in ("filler", "panel", "layered pane"):
        print(f"{'  ' * depth}[{role}] {mask(name, role)!r} {' '.join(details)}")
        depth += 1
    for i in range(node.get_child_count()):
        try:
            walk(node.get_child_at_index(i), depth, seen)
        except GLib.Error as err:
            print(f"{'  ' * depth}(gone while reading: {err.message})")


def main():
    Atspi.init()
    desktop = Atspi.get_desktop(0)
    found = False
    for i in range(desktop.get_child_count()):
        try:
            app = desktop.get_child_at_index(i)
            if app is None or "wechat" not in (app.get_name() or "").lower():
                continue
            seen = {"nodes": 0, "roles": {}}
            walk(app, 0, seen)
        except GLib.Error as err:
            print(f"(an app went away while being read: {err.message})")
            continue
        found = True
        print(f"{seen['nodes']} parts: {seen['roles']}")
    if not found:
        sys.exit("WeChat isn't on the accessibility bus yet.")


if __name__ == "__main__":
    join_session()
    import gi

    gi.require_version("Atspi", "2.0")
    from gi.repository import Atspi, GLib

    main()
