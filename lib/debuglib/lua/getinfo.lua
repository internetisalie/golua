local function aFunction(...)
    local i = debug.getinfo(...)
    if not i then
        print("none")
    else
        print(i.name, i.currentline, i.source)
    end
end

local function foo(...)
    aFunction(...)
    return 1 -- avoid TCO
end

foo(1)
--> =aFunction	2	luatest

foo(2)
--> =foo	11	luatest

foo(0)
--> =getinfo	0	[Go]

foo(10)
--> =none

print(pcall(debug.getinfo))
--> ~false\t.*: bad argument #1.*

foo(foo)
--> =foo	-1	luatest

-- Get a thread
function cofoo()
    cobar()
end

function cobar()
    coroutine.yield(1)
end

co = coroutine.create(cofoo)
print(coroutine.resume(co))
--> =true	1

-- Check getinfo in the thread

print(pcall(foo, co))
--> ~false\t.*: missing argument: f.*

foo(co, 1)
--> =cobar	39	luatest

foo(co, 2)
--> =cofoo	35	luatest

print(pcall(foo, co, true))
--> ~false\t.*

foo(co, 1.0)
--> =cobar	39	luatest

print(pcall(foo, co, 1.5))
--> ~false\t.*

-- Enriched DebugInfo fields and `what` filtering
local up1, up2 = 10, 20
local function meta(a, b, ...)
    local s = debug.getinfo(1, "S")
    print(s.what, s.linedefined, s.lastlinedefined, s.short_src, s.currentline, s.name)
    local l = debug.getinfo(1, "l")
    print(l.currentline, l.source)
    local u = debug.getinfo(1, "u")
    print(u.nups, u.nparams, u.isvararg, u.source)
    local f = debug.getinfo(1, "f")
    print(f.func == meta, f.name)
    local mainInfo = debug.getinfo(2, "S")
    print(mainInfo.what, mainInfo.linedefined, mainInfo.lastlinedefined)
    local cInfo = debug.getinfo(0, "Snl")
    print(cInfo.what, cInfo.name, cInfo.currentline, cInfo.linedefined)
    return a + b + up1 + up2
end
meta(1, 2, 3)
--> =Lua	68	82	luatest	nil	nil
--> =71	nil
--> =4	2	true	nil
--> =true	nil
--> =main	0	0
--> =C	getinfo	0	-1

-- Function value info with `Su`
local function fixed(x) return x end
local fi = debug.getinfo(fixed, "Su")
print(fi.what, fi.linedefined, fi.lastlinedefined, fi.nparams, fi.isvararg, fi.nups)
--> =Lua	92	92	1	false	0

-- Invalid `what` option
print(pcall(debug.getinfo, 1, "Z"))
--> ~false\t.*invalid option.*

