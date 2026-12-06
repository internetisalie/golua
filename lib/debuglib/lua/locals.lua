-- config: debuginfo
-- Function parameter inspection via debug.getlocal(f, i)
local function params(alpha, beta, gamma)
    return alpha
end
print(debug.getlocal(params, 1))
--> =alpha
print(debug.getlocal(params, 2))
--> =beta
print(debug.getlocal(params, 3))
--> =gamma
print(debug.getlocal(params, 4))
--> =nil
print(debug.getlocal(params, 0))
--> =nil
print(debug.getlocal(params, -1))
--> =nil
print(debug.getlocal(print, 1))
--> =nil

local obj = {}
function obj:method(x, y)
    return x + y
end
print(debug.getlocal(obj.method, 1), debug.getlocal(obj.method, 2), debug.getlocal(obj.method, 3))
--> =self	x	y

-- Stack frame local inspection & mutation
local function inspectAndMutate(a, b)
    local x = a + b
    local y = x * 2
    local n1, v1 = debug.getlocal(1, 1)
    local n2, v2 = debug.getlocal(1, 2)
    local n3, v3 = debug.getlocal(1, 3)
    local n4, v4 = debug.getlocal(1, 4)
    print(n1, v1, n2, v2, n3, v3, n4, v4)
    local setName = debug.setlocal(1, 3, 100)
    print(setName, x, y)
    return a + b + x + y
end
print(inspectAndMutate(3, 4))
--> =a	3	b	4	x	7	y	14
--> =x	100	14
--> =121

-- Shadowed locals in nested blocks
local function shadowed()
    local x = "outer"
    do
        local x = "inner"
        local found = {}
        for i = 1, 10 do
            local n, v = debug.getlocal(1, i)
            if not n then break end
            if n == "x" then
                found[#found + 1] = v
            end
        end
        print(table.concat(found, ","))
        -- Mutate inner x (2nd x slot)
        local innerIdx
        for i = 1, 10 do
            local n = debug.getlocal(1, i)
            if not n then break end
            if n == "x" then innerIdx = i end
        end
        debug.setlocal(1, innerIdx, "changed-inner")
        print(x)
    end
    print(x)
end
shadowed()
--> =outer,inner
--> =changed-inner
--> =outer

-- Boxed / captured local inspection and mutation
local function boxed()
    local c = 10
    local function readC() return c end
    local cIdx
    for i = 1, 10 do
        local n, v = debug.getlocal(1, i)
        if not n then break end
        if n == "c" then
            cIdx = i
            print(n, v)
        end
    end
    debug.setlocal(1, cIdx, 42)
    print(readC(), c)
end
boxed()
--> =c	10
--> =42	42

-- Varargs via negative indices
local function varargTest(first, ...)
    local n1, v1 = debug.getlocal(1, -1)
    local n2, v2 = debug.getlocal(1, -2)
    local n3, v3 = debug.getlocal(1, -3)
    print(n1, v1, n2, v2, n3, v3)
    local sn = debug.setlocal(1, -2, "TWO")
    print(sn)
    return first, ...
end
print(varargTest("head", "one", "two"))
--> =(vararg)	one	(vararg)	two	nil	nil
--> =(vararg)
--> =head	one	TWO

-- Caller frame inspection (level 2)
local function callee()
    local n, v = debug.getlocal(2, 1)
    print(n, v)
    debug.setlocal(2, 1, 999)
    return 0
end
local function caller()
    local secret = 77
    local _ = callee()
    return secret
end
print(caller())
--> =secret	77
--> =999

-- Coroutine thread inspection and mutation
local co = coroutine.create(function(p)
    local localVal = p * 10
    coroutine.yield(localVal)
    return p, localVal
end)
print(coroutine.resume(co, 5))
--> =true	50
print(debug.getlocal(co, 1, 1))
--> =p	5
print(debug.getlocal(co, 1, 2))
--> =localVal	50
print(debug.setlocal(co, 1, 2, 555))
--> =localVal
print(coroutine.resume(co))
--> =true	5	555

-- Level 0 (C/Go function) returns nil; out-of-range level raises error
print(debug.getlocal(0, 1))
--> =nil
print(debug.setlocal(0, 1, 123))
--> =nil
print(pcall(debug.getlocal, -1, 1))
--> ~false\t.*level out of range.*
print(pcall(debug.getlocal, 999, 1))
--> ~false\t.*level out of range.*
print(pcall(debug.setlocal, -1, 1, 1))
--> ~false\t.*level out of range.*
print(pcall(debug.setlocal, 999, 1, 1))
--> ~false\t.*level out of range.*
