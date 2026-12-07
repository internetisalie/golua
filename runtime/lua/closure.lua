local function counter(start, step)
    return function()
        local val = start
        start = start + step
        return val
    end
end

local nxt = counter(5, 3)
print(nxt(), nxt(), nxt(), nxt())
--> =5	8	11	14

local function fib(a, b)
    return function()
        local c = a
        a, b = b, a + b
        return c
    end
end

local f = fib(1, 1)
print(f(), f(), f(), f(), f(), f())
--> =1	1	2	3	5	8

-- equality of closures
local function mkf()
    return function(x) return x + _ENV.x end
end

print(mkf() == mkf())
--> =true

-- A captured local whose initialiser branches is written on each branch:
-- its box must be made before the branches, not at the first write in the
-- code, which the other branch skips.
local function pos(t)
    local p = t and t.pos or nil
    return function() return p end
end

print(pos(nil)(), pos({pos=1})())
--> =nil	1

local function pick(a, b)
    local p, q = (a and a.x) or (b and b.y) or 0, a and 1 or 2
    return function() return p, q end
end

print(pick(nil, nil)())
--> =0	2

print(pick(nil, {y=3})())
--> =3	2

-- In a loop, still a new box each time round.
local fs = {}
for i = 1, 3 do
    local p = i % 2 == 0 and i or nil
    fs[i] = function() p = (p or 0) + 10; return p end
end

print(fs[1](), fs[2](), fs[3](), fs[2]())
--> =10	12	10	22
