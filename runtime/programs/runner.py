# Runs a program the model wrote, inside the sandbox. It talks to PromptKit over
# the stdin and stdout it was started with, one JSON value a line:
#
#   in   {"code": ..., "tools": [names and prefixes]}
#   out  {"ready": true}
#   out  {"id": 1, "call": "get_limit", "args": {...}}    any number, at any time
#   in   {"id": 1, "result": ...} or {"id": 1, "error": "..."}
#   out  {"output": "..."}                                as the program prints
#   out  {"error": "..."}                                 when it fails
#   out  {"done": true}
#
# The program has neither: it, and what it starts, read nothing and print into a
# pipe that is passed on.
import builtins, codecs, io, itertools, json, os, queue, re, sys, threading, traceback


class ToolError(Exception):
    """A tool that did not run, or failed."""


def main():
    replies = os.fdopen(os.dup(0), "r", encoding="utf-8")
    wire = os.fdopen(os.dup(1), "w", encoding="utf-8")
    nothing = os.open(os.devnull, os.O_RDWR)
    printed, printing = os.pipe()
    os.dup2(nothing, 0)
    os.dup2(printing, 1)
    os.dup2(printing, 2)
    os.close(printing)
    for stream in (sys.stdout, sys.stderr):
        stream.reconfigure(encoding="utf-8", errors="backslashreplace", write_through=True)
    lock, waiting, ids, process = threading.Lock(), {}, itertools.count(1), os.getpid()

    def send(value):
        line = json.dumps(value, separators=(",", ":"), allow_nan=False) + "\n"
        with lock:
            wire.write(line)
            wire.flush()

    def read_replies():
        for line in replies:
            try:
                reply = json.loads(line)
            except Exception as e:  # a number too long for Python, for one
                call = int(re.match(r'\{"id":(\d+)', line).group(1))
                reply = {"id": call, "error": "the tool ran, and its result cannot be read: %r" % e}
            answer = waiting.pop(reply["id"], None)
            if answer:
                answer.put(reply)

    def pass_on_output():
        decoder = codecs.getincrementaldecoder("utf-8")("backslashreplace")
        while True:
            data = os.read(printed, 65536)
            text = decoder.decode(data, final=not data)
            if text:
                send({"output": text})
            if not data:
                return

    def call_tool(name, /, **args):
        """Call the tool with these arguments and return its result."""
        if not isinstance(name, str) or not name:
            raise TypeError("the name of a tool is a string, not %r" % (name,))
        if os.getpid() != process:  # the answer would go to the program itself
            raise ToolError("tools can be called from the program and its threads, not from another process")
        call, answer = next(ids), queue.SimpleQueue()
        waiting[call] = answer
        send({"id": call, "call": name, "args": args})
        reply = answer.get()
        if "error" in reply:
            raise ToolError(reply["error"])
        return reply.get("result")

    def print_whole(*values, sep=None, end=None, file=None, flush=False):
        """print, in one piece: lines from several threads stay whole."""
        text = io.StringIO()
        print(*values, sep=sep, end=end, file=text)
        file = sys.stdout if file is None else file
        file.write(text.getvalue())
        if flush:
            file.flush()

    start = json.loads(replies.readline())

    def function(tool):
        return lambda **args: call_tool(tool, **args)

    class Names(dict):
        """The program's names, with a function for each tool a prefix allows."""

        def __missing__(self, name):
            for tool in start["tools"]:
                if tool.endswith("*") and name.startswith(tool[:-1]) and not hasattr(builtins, name):
                    return function(name)
            raise KeyError(name)

    threading.Thread(target=read_replies, daemon=True).start()
    output = threading.Thread(target=pass_on_output, daemon=True)
    output.start()
    send({"ready": True})
    error = ""
    try:
        names = Names({tool: function(tool) for tool in start["tools"] if not tool.endswith("*")})
        names.update(__name__="__main__", call_tool=call_tool, ToolError=ToolError, print=print_whole)
        exec(compile(start["code"], "program.py", "exec"), names)
    except SystemExit as e:
        error = "" if e.code in (None, 0) else "SystemExit: %s" % e.code
    except BaseException as e:
        # From the program's first line on: what is above it is this file.
        e.__traceback__ = e.__traceback__.tb_next
        error = "".join(traceback.format_exception(type(e), e, e.__traceback__))
    if os.getpid() != process:  # a copy the program made of itself: only it ends
        if error:
            sys.stderr.write(error)
        os._exit(1 if error else 0)
    if error:
        send({"error": error[-4000:]})
    # As Python does before it exits: wait for the threads the program started.
    threading._shutdown()
    # The pipe ends once nothing prints into it. Something the program left running
    # may still have it: that is not waited for.
    os.dup2(nothing, 1)
    os.dup2(nothing, 2)
    output.join(1)
    send({"done": True})
    os._exit(0)


main()
